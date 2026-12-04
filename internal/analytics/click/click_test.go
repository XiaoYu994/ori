package click

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestReferrerHost(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty is direct", "", ReferrerDirect},
		{"host only", "https://news.ycombinator.com/item?id=1", "news.ycombinator.com"},
		{"lower case", "https://News.Example.COM/path", "news.example.com"},
		{"strip one www", "https://www.example.com/path", "example.com"},
		{"keep second www", "https://www.www.example.com/path", "www.example.com"},
		{"no scheme", "//example.com/path", "example.com"},
		{"invalid", "://bad", ReferrerOther},
		{"invalid utf8", "https://example.com/\xff", ReferrerOther},
		{"control char in host", "https://evil\x00.example/path", ReferrerOther},
		{"no host", "not a url", ReferrerOther},
		{"too long", "https://example.com/" + string(bytes.Repeat([]byte("a"), maxRefererBytes)), ReferrerOther},
		{"host too long", "https://" + string(bytes.Repeat([]byte("a"), 256)) + ".com", ReferrerOther},
		{"plain www", "https://www.", ReferrerOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := referrerHost(tt.raw); got != tt.want {
				t.Errorf("referrerHost(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestNewClickUserAgentClassification(t *testing.T) {
	at := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	salt := []byte("test-salt")

	tests := []struct {
		name        string
		ua          string
		country     string
		trigger     string
		wantBot     bool
		wantDevice  string
		wantOS      string
		wantBrowser string
		wantCountry string
		wantTrigger string
	}{
		{
			name:        "chrome on windows",
			ua:          "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
			country:     "us",
			wantDevice:  DeviceDesktop,
			wantOS:      OSWindows,
			wantBrowser: BrowserChrome,
			wantCountry: "US",
			wantTrigger: TriggerClick,
		},
		{
			name:        "edge on macos",
			ua:          "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.0.0",
			wantDevice:  DeviceDesktop,
			wantOS:      OSMacOS,
			wantBrowser: BrowserEdge,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "firefox on linux",
			ua:          "Mozilla/5.0 (X11; Linux x86_64; rv:124.0) Gecko/20100101 Firefox/124.0",
			wantDevice:  DeviceDesktop,
			wantOS:      OSLinux,
			wantBrowser: BrowserFirefox,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "chrome on chromeos",
			ua:          "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
			wantDevice:  DeviceDesktop,
			wantOS:      OSChromeOS,
			wantBrowser: BrowserChrome,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "safari on iphone",
			ua:          "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1",
			trigger:     TriggerQR,
			wantDevice:  DeviceMobile,
			wantOS:      OSIOS,
			wantBrowser: BrowserSafari,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerQR,
		},
		{
			name:        "ipad tablet",
			ua:          "Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/604.1",
			wantDevice:  DeviceTablet,
			wantOS:      OSIOS,
			wantBrowser: BrowserSafari,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "chrome on android mobile",
			ua:          "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Mobile Safari/537.36",
			wantDevice:  DeviceMobile,
			wantOS:      OSAndroid,
			wantBrowser: BrowserChrome,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "android tablet",
			ua:          "Mozilla/5.0 (Linux; Android 13; SM-X700) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36",
			wantDevice:  DeviceTablet,
			wantOS:      OSAndroid,
			wantBrowser: BrowserChrome,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "samsung browser on android",
			ua:          "Mozilla/5.0 (Linux; Android 13; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/23.0 Chrome/115.0.0.0 Mobile Safari/537.36",
			wantDevice:  DeviceMobile,
			wantOS:      OSAndroid,
			wantBrowser: BrowserSamsung,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "opera on windows",
			ua:          "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 OPR/106.0.0.0",
			wantDevice:  DeviceDesktop,
			wantOS:      OSWindows,
			wantBrowser: BrowserOpera,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "wechat webview overrides chrome/safari tokens",
			ua:          "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.47(0x18002f2b) NetType/WIFI Language/zh_CN",
			wantDevice:  DeviceMobile,
			wantOS:      OSIOS,
			wantBrowser: BrowserWeChat,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "wecom takes precedence over micromessenger",
			ua:          "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/116.0.0.0 Mobile Safari/537.36 wxwork/4.1.20 MicroMessenger/7.0.1",
			wantDevice:  DeviceMobile,
			wantOS:      OSAndroid,
			wantBrowser: BrowserWeCom,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "dingtalk webview",
			ua:          "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 DingTalk(7.5.0)",
			wantDevice:  DeviceMobile,
			wantOS:      OSAndroid,
			wantBrowser: BrowserDingTalk,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "lark webview",
			ua:          "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Lark/7.10.0",
			wantDevice:  DeviceMobile,
			wantOS:      OSIOS,
			wantBrowser: BrowserLark,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "cubot android phone not misclassified as bot",
			ua:          "Mozilla/5.0 (Linux; Android 13; CUBOT NOTE 20) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36",
			wantDevice:  DeviceMobile,
			wantOS:      OSAndroid,
			wantBrowser: BrowserChrome,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "skylark token not misclassified as lark browser",
			ua:          "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Skylark/1.0",
			wantDevice:  DeviceDesktop,
			wantOS:      OSLinux,
			wantBrowser: BrowserChrome,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:       "word bounded custom bot",
			ua:         "Acme my-bot/1.0 (+https://example.com)",
			wantBot:    true,
			wantDevice: DeviceBot,
		},
		{
			name:        "qq webview",
			ua:          "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 (KHTML, like Gecko) Mobile Safari/537.36 QQ/9.0.10",
			wantDevice:  DeviceMobile,
			wantOS:      OSAndroid,
			wantBrowser: BrowserQQ,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "weibo webview",
			ua:          "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Weibo (iPhone15,2__weibo__14.0.0)",
			wantDevice:  DeviceMobile,
			wantOS:      OSIOS,
			wantBrowser: BrowserWeibo,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "instagram webview not misclassified as bot",
			ua:          "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/21A329 Instagram 310.0.0.21.111",
			wantDevice:  DeviceMobile,
			wantOS:      OSIOS,
			wantBrowser: BrowserInstagram,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "curl cli not misclassified as bot",
			ua:          "curl/8.4.0",
			wantDevice:  DeviceOther,
			wantOS:      OSOther,
			wantBrowser: BrowserCLI,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "go http client cli not misclassified as bot",
			ua:          "Go-http-client/2.0",
			wantDevice:  DeviceOther,
			wantOS:      OSOther,
			wantBrowser: BrowserCLI,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:        "smoke custom client",
			ua:          "smoke-client-a",
			wantDevice:  DeviceOther,
			wantOS:      OSOther,
			wantBrowser: BrowserOther,
			wantCountry: CountryUnknown,
			wantTrigger: TriggerClick,
		},
		{
			name:       "googlebot",
			ua:         "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
			country:    "US",
			trigger:    TriggerQR,
			wantBot:    true,
			wantDevice: DeviceBot,
		},
		{
			name:       "whatsapp preview crawler",
			ua:         "WhatsApp/2.23.20.0 A",
			wantBot:    true,
			wantDevice: DeviceBot,
		},
		{
			name:       "slack link preview crawler",
			ua:         "Slack-ImgProxy (+https://api.slack.com/robots)",
			wantBot:    true,
			wantDevice: DeviceBot,
		},
		{
			name:       "telegram bot crawler",
			ua:         "TelegramBot (like TwitterBot)",
			wantBot:    true,
			wantDevice: DeviceBot,
		},
		{
			name:       "gptbot crawler",
			ua:         "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko); compatible; GPTBot/1.0; +https://openai.com/gptbot",
			wantBot:    true,
			wantDevice: DeviceBot,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewClick(Input{
				TenantID:  7,
				LinkID:    42,
				At:        at,
				Referer:   "https://news.ycombinator.com/item?id=1",
				UserAgent: tt.ua,
				ClientIP:  "203.0.113.9",
				Country:   tt.country,
				Trigger:   tt.trigger,
				Salt:      salt,
			})
			if got.TenantID != 7 || got.LinkID != 42 {
				t.Fatalf("TenantID/LinkID = (%d, %d), want (7, 42)", got.TenantID, got.LinkID)
			}
			if got.IsBot != tt.wantBot {
				t.Fatalf("IsBot = %v, want %v (click=%+v)", got.IsBot, tt.wantBot, got)
			}
			if got.Device != tt.wantDevice {
				t.Errorf("Device = %q, want %q", got.Device, tt.wantDevice)
			}
			if tt.wantBot {
				if got.VisitorHash != nil {
					t.Errorf("bot VisitorHash = %x, want nil", got.VisitorHash)
				}
				if got.Referrer != "" || got.OS != "" || got.Browser != "" || got.Country != "" || got.Trigger != "" {
					t.Errorf("bot human dimensions populated: %+v", got)
				}
				return
			}
			if got.OS != tt.wantOS {
				t.Errorf("OS = %q, want %q", got.OS, tt.wantOS)
			}
			if got.Browser != tt.wantBrowser {
				t.Errorf("Browser = %q, want %q", got.Browser, tt.wantBrowser)
			}
			if got.Country != tt.wantCountry {
				t.Errorf("Country = %q, want %q", got.Country, tt.wantCountry)
			}
			if got.Trigger != tt.wantTrigger {
				t.Errorf("Trigger = %q, want %q", got.Trigger, tt.wantTrigger)
			}
			if len(got.VisitorHash) != VisitorHashBytes {
				t.Errorf("VisitorHash len = %d, want %d", len(got.VisitorHash), VisitorHashBytes)
			}
		})
	}
}

func TestNormalizeCountryAndTrigger(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"cn", "CN"},
		{" us ", "US"},
		{"XX", CountryUnknown},
		{"T1", CountryUnknown},
		{"", CountryUnknown},
		{"USA", CountryUnknown},
		{"12", CountryUnknown},
	} {
		if got := NormalizeCountry(tc.raw); got != tc.want {
			t.Errorf("NormalizeCountry(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if got := TriggerFromQuery("1"); got != TriggerQR {
		t.Errorf("TriggerFromQuery(1) = %q, want %q", got, TriggerQR)
	}
	if got := TriggerFromQuery("0"); got != TriggerClick {
		t.Errorf("TriggerFromQuery(0) = %q, want %q", got, TriggerClick)
	}
	if got := TriggerFromQuery(""); got != TriggerClick {
		t.Errorf("TriggerFromQuery(\"\") = %q, want %q", got, TriggerClick)
	}
}

func TestVisitorHashChangesByDayAndMetadata(t *testing.T) {
	salt := []byte("test-salt")
	day := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	chromeWin := UserAgentSummary{Device: DeviceDesktop, OS: OSWindows, Browser: BrowserChrome}
	firefoxLinux := UserAgentSummary{Device: DeviceDesktop, OS: OSLinux, Browser: BrowserFirefox}

	base := visitorHash(salt, day, "203.0.113.7", chromeWin)
	if len(base) != VisitorHashBytes {
		t.Fatalf("hash length = %d, want %d", len(base), VisitorHashBytes)
	}
	if !bytes.Equal(base, visitorHash(salt, day.Add(time.Hour), "203.0.113.7", chromeWin)) {
		t.Error("hash changed within the same UTC day")
	}
	if bytes.Equal(base, visitorHash(salt, day.AddDate(0, 0, 1), "203.0.113.7", chromeWin)) {
		t.Error("hash did not change across UTC days")
	}
	if bytes.Equal(base, visitorHash(salt, day, "203.0.113.8", chromeWin)) {
		t.Error("hash did not change with IP")
	}
	if bytes.Equal(base, visitorHash(salt, day, "203.0.113.7", firefoxLinux)) {
		t.Error("hash did not change with normalized UA triple")
	}
	if bytes.Equal(base, visitorHash([]byte("other-salt"), day, "203.0.113.7", chromeWin)) {
		t.Error("hash did not change with salt")
	}
	if got := visitorHash(nil, day, "203.0.113.7", chromeWin); got != nil {
		t.Errorf("hash without salt = %v, want nil", got)
	}
	if got := visitorHash(salt, day, "", chromeWin); got != nil {
		t.Errorf("hash without IP = %v, want nil", got)
	}

	// 同设备/系统/浏览器的不同 Chrome 小版本号应收敛到同一 VisitorHash。
	ua120 := NewClick(Input{
		LinkID: 1, At: day, ClientIP: "203.0.113.7", Salt: salt,
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
	})
	ua121 := NewClick(Input{
		LinkID: 1, At: day, ClientIP: "203.0.113.7", Salt: salt,
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/121.0.0.0 Safari/537.36",
	})
	if !bytes.Equal(ua120.VisitorHash, ua121.VisitorHash) {
		t.Error("same client across browser minor version did not converge to same VisitorHash")
	}

	// Zero At defaults to current UTC timestamp.
	zeroClick := NewClick(Input{LinkID: 1, ClientIP: "203.0.113.7", Salt: salt})
	if zeroClick.At.IsZero() {
		t.Error("NewClick zero At was not defaulted")
	}
}

func TestNewClickTruncatesUserAgent(t *testing.T) {
	longUA := string(bytes.Repeat([]byte("a"), maxUserAgentBytes+100))
	base := NewClick(Input{LinkID: 1, At: time.Now(), UserAgent: longUA, ClientIP: "203.0.113.7", Salt: []byte("salt")})
	truncated := NewClick(Input{LinkID: 1, At: time.Now(), UserAgent: longUA[:maxUserAgentBytes], ClientIP: "203.0.113.7", Salt: []byte("salt")})
	if !bytes.Equal(base.VisitorHash, truncated.VisitorHash) {
		t.Error("User-Agent was not truncated before hashing")
	}
}

func TestSummarizeUserAgent(t *testing.T) {
	tests := []struct {
		name string
		ua   string
		want UserAgentSummary
	}{
		{
			name: "empty",
			ua:   "",
			want: UserAgentSummary{Device: DeviceOther, OS: OSOther, Browser: BrowserOther},
		},
		{
			name: "chrome macos",
			ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
			want: UserAgentSummary{Device: DeviceDesktop, OS: OSMacOS, Browser: BrowserChrome},
		},
		{
			name: "iphone wechat",
			ua:   "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.47",
			want: UserAgentSummary{Device: DeviceMobile, OS: OSIOS, Browser: BrowserWeChat},
		},
		{
			name: "curl cli",
			ua:   "curl/8.7.1",
			want: UserAgentSummary{Device: DeviceOther, OS: OSOther, Browser: BrowserCLI},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SummarizeUserAgent(tt.ua); got != tt.want {
				t.Errorf("SummarizeUserAgent(%q) = %+v, want %+v", tt.ua, got, tt.want)
			}
		})
	}
}

func TestUAMatcherEquivalence(t *testing.T) {
	samples := []string{
		"",
		"bot",
		"BOT",
		"my-bot/1.0",
		"cubot/1.0",
		"robot/1.0",
		"Mozilla/5.0 中文 bot",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"Slackbot-LinkExpanding 1.0",
		"Lark/7.12.0",
		"Clark/1.0",
		"Mozilla/5.0 Feishu/7.0",
		"WxWork/4.0 MicroMessenger/8.0.47",
		"WindowsWechat/3.9",
		"DingTalk/7.0",
		"MQQBrowser/14.0",
		"QQ/9.0",
		"Weibo/14.0",
		"FBAN/FBIOS; FBAV/450.0",
		"Instagram 315.0.0.21",
		"TelegramBot (like TwitterBot)",
		"curl/8.7.1",
		"Go-http-client/2.0",
		"Mozilla/5.0 (Linux; Android 14; Pixel Tablet) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 Chrome/131.0.0.0 Mobile Safari/537.36",
		"Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X)",
		"Mozilla/5.0 (Windows Phone 10.0; Android 6.0.1)",
		"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0)",
		"BlackBerry9700/5.0",
		"Mozilla/5.0 (Kindle; Silk/100.0)",
	}

	containsAnyRef := func(s string, toks []string) bool {
		for _, tok := range toks {
			if strings.Contains(s, tok) {
				return true
			}
		}
		return false
	}
	isAlphaNum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	hasWordBotRef := func(s string) bool {
		for i := 0; i <= len(s)-3; {
			idx := strings.Index(s[i:], "bot")
			if idx < 0 {
				return false
			}
			start, end := i+idx, i+idx+3
			if (start == 0 || !isAlphaNum(s[start-1])) && (end == len(s) || !isAlphaNum(s[end])) {
				return true
			}
			i = start + 1
		}
		return false
	}
	hasLarkPrefixRef := func(s string) bool {
		for i := 0; i <= len(s)-5; {
			idx := strings.Index(s[i:], "lark/")
			if idx < 0 {
				return false
			}
			start := i + idx
			if start == 0 || !isAlphaNum(s[start-1]) {
				return true
			}
			i = start + 1
		}
		return false
	}

	for _, ua := range samples {
		lower := strings.ToLower(ua)
		h := scanUAHints(ua)
		if got, want := h&uaHintCLI != 0, containsAnyRef(lower, cliTokens[:]); got != want {
			t.Errorf("CLI(%q) = %v, want %v", ua, got, want)
		}
		if got, want := h&uaHintExplicitBot != 0, containsAnyRef(lower, explicitBotTokens[:]); got != want {
			t.Errorf("ExplicitBot(%q) = %v, want %v", ua, got, want)
		}
		if got, want := h&uaHintWordBot != 0, hasWordBotRef(lower); got != want {
			t.Errorf("WordBot(%q) = %v, want %v", ua, got, want)
		}
		if got, want := h&uaHintLark != 0, hasLarkPrefixRef(lower) || strings.Contains(lower, "feishu"); got != want {
			t.Errorf("Lark(%q) = %v, want %v", ua, got, want)
		}
		if got, want := h&uaHintAndroid != 0, strings.Contains(lower, "android"); got != want {
			t.Errorf("Android(%q) = %v, want %v", ua, got, want)
		}
		if got, want := h&uaHintMobile != 0, strings.Contains(lower, "mobile"); got != want {
			t.Errorf("Mobile(%q) = %v, want %v", ua, got, want)
		}
	}
}

func TestVisitorHashPoolSaltsAndNoAliasing(t *testing.T) {
	at := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	ua := UserAgentSummary{Device: DeviceDesktop, OS: OSWindows, Browser: BrowserChrome}
	wantHMAC := func(salt []byte, ip string) []byte {
		mac := hmac.New(sha256.New, salt)
		mac.Write([]byte("v2\x002026-11-30\x00" + ip + "\x00desktop\x00windows\x00chrome"))
		return mac.Sum(nil)[:VisitorHashBytes]
	}

	s1 := []byte("salt-alpha")
	s2 := []byte("salt-beta-different-len")

	h1 := visitorHash(s1, at, "203.0.113.42", ua)
	if !bytes.Equal(h1, wantHMAC(s1, "203.0.113.42")) {
		t.Fatalf("salt1 hash mismatch")
	}
	// 篡改已返回切片不应污染池中复用缓冲。
	for i := range h1 {
		h1[i] = 0xff
	}

	h2 := visitorHash(s2, at, "203.0.113.42", ua)
	if !bytes.Equal(h2, wantHMAC(s2, "203.0.113.42")) {
		t.Fatalf("salt2 hash mismatch")
	}
	h1Again := visitorHash(s1, at, "203.0.113.42", ua)
	if !bytes.Equal(h1Again, wantHMAC(s1, "203.0.113.42")) {
		t.Fatalf("salt1 repeated hash mismatch after mutation")
	}
}

func TestReferrerHostFastPathEquivalence(t *testing.T) {
	refImpl := func(raw string) string {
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
	cases := []string{
		"",
		"https://www.google.com/search?q=ori",
		"https://WWW.Example.COM:8443/path?a=1#frag",
		"http://user:pass@Sub.Example.org:8080/a",
		"https://[::1]:8443/ipv6",
		"//www.cdn.example.com/a",
		"https://example.com/%zz",
		"https://example.com/\x7f",
		"https://example.com:badport/a",
		"https://example.com:/empty-port",
		"https://www.:80/only-www",
		"https://host^bad.com/a",
		"https://user{bad}@example.com/a",
		`https://user"bad@example.com/a`,
		"ftp://files.example.com/pub",
	}
	for _, raw := range cases {
		if got, want := referrerHost(raw), refImpl(raw); got != want {
			t.Errorf("referrerHost(%q) = %q, want %q", raw, got, want)
		}
	}
}
