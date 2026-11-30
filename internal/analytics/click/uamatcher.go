package click

import "math"

/*
uaHintMask 用单次 ASCII 大小写折叠扫描提取 User-Agent 中所有规则特征位，
替代原先的 strings.ToLower 堆分配与 ~60 次线性 strings.Contains 重复扫描。
自动机在包初始化期一次性编译为只读扁平表，请求热路径并发只读、零堆分配、O(len(ua))。
*/
type uaHintMask uint32

const (
	uaHintCLI uaHintMask = 1 << iota
	uaHintExplicitBot
	uaHintWordBot

	uaHintWeCom
	uaHintWeChat
	uaHintDingTalk
	uaHintLark
	uaHintQQ
	uaHintWeibo
	uaHintFacebook
	uaHintInstagram
	uaHintTelegram

	uaHintIPad
	uaHintIPhone
	uaHintIPod
	uaHintCPUOS
	uaHintAndroid
	uaHintWindows
	uaHintMacOS
	uaHintChromeOS
	uaHintLinux

	uaHintTablet
	uaHintKindle
	uaHintSilk
	uaHintMobile
	uaHintWinPhone
	uaHintBlackberry
)

const (
	uaBoundaryBot  uint8 = 1 << 0
	uaBoundaryLark uint8 = 1 << 1
)

type uaACNode struct {
	next     [128]int16
	out      uaHintMask
	boundary uint8
}

// uaAutomaton 是编译期固定规则集的只读 Aho-Corasick 状态机，构造完成后永不修改，可无锁并发扫描。
var uaAutomaton = buildUAAutomaton()

func buildUAAutomaton() []uaACNode {
	nodes := make([]uaACNode, 1, 256)
	add := func(pattern string, mask uaHintMask, boundary uint8) {
		state := 0
		for i := range len(pattern) {
			c := pattern[i]
			if c >= 128 || (c >= 'A' && c <= 'Z') {
				panic("click: uamatcher pattern must be lowercase ASCII: " + pattern)
			}
			nxt := int(nodes[state].next[c])
			if nxt == 0 {
				nxt = len(nodes)
				if nxt > math.MaxInt16 {
					panic("click: uamatcher state overflow")
				}
				nodes = append(nodes, uaACNode{})
				nodes[state].next[c] = int16(nxt)
			}
			state = nxt
		}
		nodes[state].out |= mask
		nodes[state].boundary |= boundary
	}

	for _, tok := range cliTokens {
		add(tok, uaHintCLI, 0)
	}
	for _, tok := range explicitBotTokens {
		add(tok, uaHintExplicitBot, 0)
	}

	// App 内置浏览器特征（输出按优先级顺序由 inAppBrowserFromHints 裁决）。
	add("wxwork", uaHintWeCom, 0)
	add("micromessenger", uaHintWeChat, 0)
	add("windowswechat", uaHintWeChat, 0)
	add("dingtalk", uaHintDingTalk, 0)
	add("feishu", uaHintLark, 0)
	add("lark/", 0, uaBoundaryLark)
	add("mqqbrowser", uaHintQQ, 0)
	add("qq/", uaHintQQ, 0)
	add("weibo", uaHintWeibo, 0)
	add("fban", uaHintFacebook, 0)
	add("fbav", uaHintFacebook, 0)
	add("instagram", uaHintInstagram, 0)
	add("telegram", uaHintTelegram, 0)

	// 词界 "bot" 检查。
	add("bot", 0, uaBoundaryBot)

	// OS 与设备启发式兜底特征。
	add("ipad", uaHintIPad, 0)
	add("iphone", uaHintIPhone, 0)
	add("ipod", uaHintIPod, 0)
	add("cpu os ", uaHintCPUOS, 0)
	add("android", uaHintAndroid, 0)
	add("windows", uaHintWindows, 0)
	add("macintosh", uaHintMacOS, 0)
	add("mac os x", uaHintMacOS, 0)
	add("cros", uaHintChromeOS, 0)
	add("linux", uaHintLinux, 0)
	add("x11", uaHintLinux, 0)

	add("tablet", uaHintTablet, 0)
	add("kindle", uaHintKindle, 0)
	add("silk/", uaHintSilk, 0)
	add("mobile", uaHintMobile, 0)
	add("windows phone", uaHintWinPhone, 0)
	add("blackberry", uaHintBlackberry, 0)

	// BFS 构造失败指针并将 DFA 转移表补全，使扫描循环内部零回退分支。
	fail := make([]int, len(nodes))
	queue := make([]int, 0, len(nodes))
	for c := range 128 {
		nxt := int(nodes[0].next[c])
		if nxt != 0 {
			queue = append(queue, nxt)
		}
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		fu := fail[u]
		nodes[u].out |= nodes[fu].out
		nodes[u].boundary |= nodes[fu].boundary
		for c := range 128 {
			v := int(nodes[u].next[c])
			if v != 0 {
				fail[v] = int(nodes[fu].next[c])
				queue = append(queue, v)
			} else {
				nodes[u].next[c] = nodes[fu].next[c]
			}
		}
	}
	return nodes
}

// scanUAHints 在单次 O(len(ua)) 扫描中完成大小写折叠、多模式匹配与词界校验，零堆分配。
func scanUAHints(ua string) uaHintMask {
	nodes := uaAutomaton
	state := 0
	var mask uaHintMask
	for i := range len(ua) {
		c := ua[i]
		if c >= 128 {
			state = 0
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		state = int(nodes[state].next[c])
		mask |= nodes[state].out
		if b := nodes[state].boundary; b != 0 {
			if b&uaBoundaryBot != 0 && mask&uaHintWordBot == 0 {
				start := i - 2
				end := i + 1
				leftOK := start == 0 || !isASCIIAlphaNumFold(ua[start-1])
				rightOK := end == len(ua) || !isASCIIAlphaNumFold(ua[end])
				if leftOK && rightOK {
					mask |= uaHintWordBot
				}
			}
			if b&uaBoundaryLark != 0 && mask&uaHintLark == 0 {
				start := i - 4
				if start == 0 || !isASCIIAlphaNumFold(ua[start-1]) {
					mask |= uaHintLark
				}
			}
		}
	}
	return mask
}

func isASCIIAlphaNumFold(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func inAppBrowserFromHints(h uaHintMask) string {
	switch {
	// 企业微信常同时带 wxwork 与 MicroMessenger，必须先判 wxwork。
	case h&uaHintWeCom != 0:
		return BrowserWeCom
	case h&uaHintWeChat != 0:
		return BrowserWeChat
	case h&uaHintDingTalk != 0:
		return BrowserDingTalk
	case h&uaHintLark != 0:
		return BrowserLark
	case h&uaHintQQ != 0:
		return BrowserQQ
	case h&uaHintWeibo != 0:
		return BrowserWeibo
	case h&uaHintFacebook != 0:
		return BrowserFacebook
	case h&uaHintInstagram != 0:
		return BrowserInstagram
	case h&uaHintTelegram != 0:
		return BrowserTelegram
	default:
		return ""
	}
}
