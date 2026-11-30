/*
Package click 异步累计短链点击，并负责来源、设备、系统、浏览器、国家、触发方式和访客的归类。

跳转请求构造一次 Click 后放进缓冲 channel。后台 goroutine 按批交给存储，
进程退出前由 Close 把缓冲区排空。这条 goroutine 在 New 里启动，
在 channel 被关闭且排空写完后退出。入口会 recover：panic 时停掉记录，
并把错误交给 Close。
*/
package click

import (
	"crypto/hmac"
	"crypto/sha256"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/medama-io/go-useragent"
	"github.com/medama-io/go-useragent/agents"

	"ori/internal/link"
)

/*
一次点击的元数据上限。超长头来自客户端，直接哈希或分类会放大内存和 CPU 开销。
Referer 超限直接归 other；User-Agent 截断后再参与分类和哈希。
*/
const (
	maxRefererBytes   = 2048
	maxUserAgentBytes = 512
	maxBrowserBytes   = 64
	// VisitorHashBytes 是按天访客哈希截断后的字节数，写入 link_visitors_daily 前由存储层核对。
	VisitorHashBytes = 16
)

// 维度名同时用于点击写入与统计读取，取值与数据库 CHECK 约束保持一致。
const (
	DimensionReferrer = "referrer"
	DimensionDevice   = "device"
	DimensionCountry  = "country"
	DimensionOS       = "os"
	DimensionBrowser  = "browser"
	DimensionTrigger  = "trigger"
)

// 来源、设备、系统、浏览器、国家与触发方式的固定取值。固定维度的切片顺序也是统计接口补零的顺序。
const (
	ReferrerDirect = "direct"
	ReferrerOther  = "other"

	DeviceDesktop = "desktop"
	DeviceMobile  = "mobile"
	DeviceTablet  = "tablet"
	DeviceBot     = "bot"
	DeviceOther   = "other"

	OSIOS      = "ios"
	OSAndroid  = "android"
	OSWindows  = "windows"
	OSMacOS    = "macos"
	OSLinux    = "linux"
	OSChromeOS = "chromeos"
	OSOther    = "other"

	TriggerClick = "click"
	TriggerQR    = "qr"

	CountryUnknown = "unknown"

	BrowserWeChat         = "wechat"
	BrowserWeCom          = "wecom"
	BrowserDingTalk       = "dingtalk"
	BrowserLark           = "lark"
	BrowserQQ             = "qq"
	BrowserWeibo          = "weibo"
	BrowserFacebook       = "facebook"
	BrowserInstagram      = "instagram"
	BrowserTelegram       = "telegram"
	BrowserCLI            = "cli"
	BrowserChrome         = "chrome"
	BrowserSafari         = "safari"
	BrowserFirefox        = "firefox"
	BrowserEdge           = "edge"
	BrowserOpera          = "opera"
	BrowserSamsung        = "samsung"
	BrowserVivaldi        = "vivaldi"
	BrowserIE             = "ie"
	BrowserAndroidBrowser = "android_browser"
	BrowserSilk           = "silk"
	BrowserYandex         = "yandex"
	BrowserHuawei         = "huawei"
	BrowserFalkon         = "falkon"
	BrowserNintendo       = "nintendo"
	BrowserOther          = "other"
)

// uaParser 基于只读混合前缀树解析主流浏览器、OS、设备与爬虫；NewParser 内部通过 sync.Once 构造并可安全并发读取。
var uaParser = useragent.NewParser()

// DeviceCategories 返回统计接口固定返回的设备类别，顺序固定。
func DeviceCategories() []string {
	return []string{DeviceDesktop, DeviceMobile, DeviceTablet, DeviceBot, DeviceOther}
}

// OSCategories 返回统计接口固定返回的操作系统类别，顺序固定。
func OSCategories() []string {
	return []string{OSIOS, OSAndroid, OSWindows, OSMacOS, OSLinux, OSChromeOS, OSOther}
}

// TriggerCategories 返回统计接口固定返回的访问触发方式类别，顺序固定。
func TriggerCategories() []string {
	return []string{TriggerClick, TriggerQR}
}

/*
Click 是一次跳转产生的点击。

At 在进入 Recorder 时取，不等到批量写出；日期与整点小时按 At.UTC() 计算，
写库延迟不会挪动时间桶。
IsBot 为 true 时，点击计入总数与 bot_clicks 及 device=bot，不写入 link_visitors_daily
和人类分析维度（referrer/country/os/browser/trigger）。
VisitorHash 是 16 字节的按天伪匿名哈希，没有访客信息或为爬虫时为 nil。
*/
type Click struct {
	LinkID      int64
	At          time.Time
	IsBot       bool
	Referrer    string
	Device      string
	OS          string
	Browser     string
	Country     string
	Trigger     string
	VisitorHash []byte
}

/*
Input 描述构造一次点击所需的请求元数据。
Referer 和 UserAgent 为原始请求头，ClientIP 为已经校验过的客户端地址，
Country 为代理头或离线 MMDB 解析出的国家代码，Trigger 为访问触发方式。
*/
type Input struct {
	LinkID    int64
	At        time.Time
	Referer   string
	UserAgent string
	ClientIP  string
	Country   string
	Trigger   string
	Salt      []byte
}

// UserAgentSummary 是对客户端 User-Agent 解析后得到的结构化设备、系统与浏览器归类。
type UserAgentSummary struct {
	Device  string
	OS      string
	Browser string
}

/*
SummarizeUserAgent 复用统一 User-Agent 解析器归类客户端设备、操作系统与浏览器，
供管理台多设备活跃会话展示复用，避免维护第二套解析规则。
*/
func SummarizeUserAgent(raw string) UserAgentSummary {
	summary, _ := classifyUserAgent(raw)
	return summary
}

/*
NewClick 从请求元数据构造一次点击。
Bot 流量会被标记为 IsBot=true 且不生成 VisitorHash、不写入人类分析维度；
命令行客户端（CLI）单独归为 Browser="cli"，不混入 Bot。
分类仅用于看板统计，不能作为安全边界。
*/
func NewClick(in Input) Click {
	at := in.At.UTC()
	if at.IsZero() {
		at = time.Now().UTC()
	}
	summary, bot := classifyUserAgent(in.UserAgent)
	if bot {
		return Click{
			LinkID: in.LinkID,
			At:     at,
			IsBot:  true,
			Device: DeviceBot,
		}
	}

	trigger := TriggerClick
	if in.Trigger == TriggerQR {
		trigger = TriggerQR
	}

	return Click{
		LinkID:      in.LinkID,
		At:          at,
		IsBot:       false,
		Referrer:    referrerHost(in.Referer),
		Device:      summary.Device,
		OS:          summary.OS,
		Browser:     summary.Browser,
		Country:     NormalizeCountry(in.Country),
		Trigger:     trigger,
		VisitorHash: visitorHash(in.Salt, at, in.ClientIP, summary),
	}
}

func classifyUserAgent(raw string) (UserAgentSummary, bool) {
	ua := truncate(raw, maxUserAgentBytes)
	lower := strings.ToLower(ua)

	cli := isCLI(lower)
	explicitBot := isExplicitBot(lower)
	var inApp string
	if !cli && !explicitBot {
		inApp = inAppBrowser(lower)
	}

	var parsed useragent.UserAgent
	if ua != "" {
		// go-useragent 前缀树区分大小写，需传入截断后的原始 User-Agent。
		parsed = uaParser.Parse(ua)
	}

	// CLI 工具与已识别的 App 内置浏览器（如 Instagram WebView）不交给库的 Bot 与通用 "bot" 词界判定，避免误伤。
	bot := explicitBot || (!cli && inApp == "" && (hasWordBoundedBot(lower) || parsed.IsBot()))
	if bot {
		return UserAgentSummary{
			Device:  DeviceBot,
			OS:      OSOther,
			Browser: BrowserOther,
		}, true
	}

	osName := resolveOS(lower, parsed, cli)
	device := resolveDevice(lower, parsed, osName, cli)
	browser := resolveBrowser(parsed, inApp, cli)
	return UserAgentSummary{
		Device:  device,
		OS:      osName,
		Browser: browser,
	}, false
}

/*
NormalizeCountry 校验并标准化两位 ISO 3166-1 alpha-2 国家/地区码。
剔除代理常用占位符 "XX"（未知）与 "T1"（Tor），非法或空值统一返回 CountryUnknown。
*/
func NormalizeCountry(raw string) string {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if len(code) != 2 {
		return CountryUnknown
	}
	if code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
		return CountryUnknown
	}
	if code == "XX" || code == "T1" {
		return CountryUnknown
	}
	return code
}

// TriggerFromQuery 把跳转查询参数 qr 映射为触发方式；仅明确传入 "1" 视为二维码扫码。
func TriggerFromQuery(qr string) string {
	if qr == "1" {
		return TriggerQR
	}
	return TriggerClick
}

/*
referrerHost 只保留 Referer 的 host：转小写并去掉一个前导 www.。
空值记 direct；非法、没有 hostname 或超过 255 字节记 other。
不存完整 URL，活动归因（UTM）不纳入维度统计。
*/
func referrerHost(raw string) string {
	if raw == "" {
		return ReferrerDirect
	}
	if len(raw) > maxRefererBytes || !utf8.ValidString(raw) {
		return ReferrerOther
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ReferrerOther
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	if host == "" || len(host) > 255 || hasASCIIControl(host) {
		return ReferrerOther
	}
	return host
}

func hasASCIIControl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func resolveOS(lower string, parsed useragent.UserAgent, cli bool) string {
	if cli {
		return OSOther
	}
	switch parsed.OS() {
	case agents.OSIOS:
		return OSIOS
	case agents.OSAndroid:
		return OSAndroid
	case agents.OSWindows:
		return OSWindows
	case agents.OSMacOS:
		return OSMacOS
	case agents.OSChromeOS:
		return OSChromeOS
	case agents.OSLinux, agents.OSFreeBSD, agents.OSOpenBSD:
		return OSLinux
	}
	switch {
	case strings.Contains(lower, "ipad"),
		strings.Contains(lower, "iphone"),
		strings.Contains(lower, "ipod"),
		strings.Contains(lower, "cpu os "):
		return OSIOS
	case strings.Contains(lower, "android"):
		return OSAndroid
	case strings.Contains(lower, "windows nt"),
		strings.Contains(lower, "windows"):
		return OSWindows
	case strings.Contains(lower, "macintosh"),
		strings.Contains(lower, "mac os x"):
		return OSMacOS
	case strings.Contains(lower, "cros"):
		return OSChromeOS
	case strings.Contains(lower, "linux"),
		strings.Contains(lower, "x11"):
		return OSLinux
	default:
		return OSOther
	}
}

func resolveDevice(lower string, parsed useragent.UserAgent, osName string, cli bool) string {
	if cli {
		return DeviceOther
	}
	// 先按平板启发式与库结果判定，防止无 "Mobile" 令牌的 Android 平板漏判为移动或未知设备。
	if parsed.IsTablet() ||
		strings.Contains(lower, "ipad") ||
		strings.Contains(lower, "tablet") ||
		strings.Contains(lower, "kindle") ||
		strings.Contains(lower, "silk/") ||
		(strings.Contains(lower, "android") && !strings.Contains(lower, "mobile")) {
		return DeviceTablet
	}
	if parsed.IsMobile() ||
		strings.Contains(lower, "mobile") ||
		strings.Contains(lower, "iphone") ||
		strings.Contains(lower, "ipod") ||
		strings.Contains(lower, "android") ||
		strings.Contains(lower, "windows phone") ||
		strings.Contains(lower, "blackberry") {
		return DeviceMobile
	}
	if parsed.IsDesktop() ||
		osName == OSWindows ||
		osName == OSMacOS ||
		osName == OSLinux ||
		osName == OSChromeOS {
		return DeviceDesktop
	}
	return DeviceOther
}

func resolveBrowser(parsed useragent.UserAgent, inApp string, cli bool) string {
	if inApp != "" {
		return inApp
	}
	if cli {
		return BrowserCLI
	}
	switch parsed.Browser() {
	case agents.BrowserChrome:
		return BrowserChrome
	case agents.BrowserSafari:
		return BrowserSafari
	case agents.BrowserFirefox:
		return BrowserFirefox
	case agents.BrowserEdge:
		return BrowserEdge
	case agents.BrowserOpera, agents.BrowserOperaMini:
		return BrowserOpera
	case agents.BrowserSamsung:
		return BrowserSamsung
	case agents.BrowserVivaldi:
		return BrowserVivaldi
	case agents.BrowserIE:
		return BrowserIE
	case agents.BrowserAndroid:
		return BrowserAndroidBrowser
	case agents.BrowserSilk:
		return BrowserSilk
	case agents.BrowserYandex:
		return BrowserYandex
	case agents.BrowserHuawei:
		return BrowserHuawei
	case agents.BrowserFalkon:
		return BrowserFalkon
	case agents.BrowserNintendo:
		return BrowserNintendo
	default:
		return sanitizeBrowserSlug(parsed.Browser().String())
	}
}

func sanitizeBrowserSlug(raw string) string {
	if raw == "" {
		return BrowserOther
	}
	var b strings.Builder
	b.Grow(len(raw))
	lastUnderscore := false
	for i := range len(raw) {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastUnderscore = false
			if b.Len() >= maxBrowserBytes {
				break
			}
			continue
		}
		if b.Len() > 0 && !lastUnderscore && b.Len() < maxBrowserBytes {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	s := strings.TrimRight(b.String(), "_")
	if s == "" {
		return BrowserOther
	}
	return s
}

func inAppBrowser(lower string) string {
	switch {
	// 企业微信常同时带 wxwork 与 MicroMessenger，必须先判 wxwork。
	case strings.Contains(lower, "wxwork"):
		return BrowserWeCom
	case strings.Contains(lower, "micromessenger"), strings.Contains(lower, "windowswechat"):
		return BrowserWeChat
	case strings.Contains(lower, "dingtalk"):
		return BrowserDingTalk
	case hasTokenPrefix(lower, "lark/"), strings.Contains(lower, "feishu"):
		return BrowserLark
	case strings.Contains(lower, "mqqbrowser"), strings.Contains(lower, "qq/"):
		return BrowserQQ
	case strings.Contains(lower, "weibo"):
		return BrowserWeibo
	case strings.Contains(lower, "fban"), strings.Contains(lower, "fbav"):
		return BrowserFacebook
	case strings.Contains(lower, "instagram"):
		return BrowserInstagram
	case strings.Contains(lower, "telegram"):
		return BrowserTelegram
	default:
		return ""
	}
}

// 关键词预先放在包级数组里，避免每次跳转重建切片；通用 "bot" 另走 ASCII 词界判断，避免误伤 cubot/robot 等词。
var (
	explicitBotTokens = [...]string{
		"crawler", "spider", "slurp", "facebookexternalhit", "facebookcatalog",
		"embedly", "pinterest", "headlesschrome", "lighthouse",
		"pingdom", "uptime", "gtmetrix",
		"whatsapp", "slack-imgproxy", "slackbot", "skypeuripreview",
		"telegrambot", "discordbot", "linkedinbot", "bingpreview",
		"applebot", "bytespider", "gptbot", "claudebot",
		"ahrefsbot", "semrushbot", "mediapartners", "pagespeedinsights",
	}
	cliTokens = [...]string{
		"curl/", "wget/", "httpie/", "go-http-client/",
		"python-requests/", "python-urllib/", "aiohttp/",
		"okhttp/", "java/", "apache-httpclient",
		"libwww-perl", "axios/", "node-fetch/",
	}
)

func isExplicitBot(lower string) bool {
	return containsAny(lower, explicitBotTokens[:])
}

func hasWordBoundedBot(lower string) bool {
	for i := 0; i <= len(lower)-3; {
		idx := strings.Index(lower[i:], "bot")
		if idx < 0 {
			return false
		}
		start := i + idx
		end := start + 3
		leftOK := start == 0 || !isASCIIAlphaNum(lower[start-1])
		rightOK := end == len(lower) || !isASCIIAlphaNum(lower[end])
		if leftOK && rightOK {
			return true
		}
		i = start + 1
	}
	return false
}

func hasTokenPrefix(s, prefix string) bool {
	if prefix == "" || len(s) < len(prefix) {
		return false
	}
	for i := 0; i <= len(s)-len(prefix); {
		idx := strings.Index(s[i:], prefix)
		if idx < 0 {
			return false
		}
		start := i + idx
		if start == 0 || !isASCIIAlphaNum(s[start-1]) {
			return true
		}
		i = start + 1
	}
	return false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isCLI(lower string) bool {
	return containsAny(lower, cliTokens[:])
}

func containsAny(s string, tokens []string) bool {
	for _, token := range tokens {
		if strings.Contains(s, token) {
			return true
		}
	}
	return false
}

/*
visitorHash 计算 HMAC-SHA256(salt, "v2\x00" + UTC 日期 + "\x00" + IP + "\x00" + device + "\x00" + os + "\x00" + browser)
并取前 16 字节。日期与归类三元组参与哈希，既隔离跨天关联又收敛小版本号差异带来的 UV 虚高。

不存原始 IP 和 User-Agent。盐是密钥，不能提交到仓库；换盐会让当天的
新旧哈希分裂，UV 可能偏高，所以安排在 UTC 零点后换。
*/
func visitorHash(salt []byte, at time.Time, clientIP string, ua UserAgentSummary) []byte {
	if len(salt) == 0 || clientIP == "" {
		return nil
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte("v2\x00"))
	mac.Write([]byte(link.DayKey(at)))
	mac.Write([]byte{0})
	mac.Write([]byte(clientIP))
	mac.Write([]byte{0})
	mac.Write([]byte(ua.Device))
	mac.Write([]byte{0})
	mac.Write([]byte(ua.OS))
	mac.Write([]byte{0})
	mac.Write([]byte(ua.Browser))
	sum := mac.Sum(nil)
	return sum[:VisitorHashBytes]
}

// truncate 按字节截断，避免恶意超长头放大内存和哈希开销。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
