package httpx

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

type requestMetaContextKey struct{}

// requestMeta 将入口中间件解析出的客户端 IP、可信代理标志与流式路由标志合并到单个 context 值中，
// 替代 3 次独立的 context.WithValue，缩短 context 查找链并减少每请求堆分配。
type requestMeta struct {
	clientIP     string
	trustedProxy bool
	streamRoute  bool
}

func withRequestMeta(ctx context.Context, meta requestMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestMetaContextKey{}, meta)
}

func requestMetaFrom(ctx context.Context) requestMeta {
	if ctx == nil {
		return requestMeta{}
	}
	m, _ := ctx.Value(requestMetaContextKey{}).(requestMeta)
	return m
}

// ClientIPFrom 从请求 context 取出入口中间件解析好的客户端 IP；未经过 httpx 中间件或无法解析时返回空串。
func ClientIPFrom(ctx context.Context) string {
	return requestMetaFrom(ctx).clientIP
}

// FromTrustedProxyContext 报告当前请求直连对端是否通过了入口中间件的可信代理校验。
func FromTrustedProxyContext(ctx context.Context) bool {
	return requestMetaFrom(ctx).trustedProxy
}

func isStreamRouteCtx(ctx context.Context) bool {
	return requestMetaFrom(ctx).streamRoute
}

/*
FromTrustedProxy 判断当前 HTTP 请求是否来自可信代理（与 ClientIPWithTrustedProxies 共用判定规则）：
  - trustProxy 为 false 时始终返回 false；
  - trustedProxies 为空时表示单跳反向代理模式（trusted_proxies: ["*"]），返回 true；
  - trustedProxies 非空时仅当直连对端 RemoteAddr 落入可信代理 CIDR 时返回 true。
*/
func FromTrustedProxy(r *http.Request, trustProxy bool, trustedProxies []netip.Prefix) bool {
	if r == nil || !trustProxy {
		return false
	}
	if len(trustedProxies) == 0 {
		return true
	}
	peerIP, _, peerOK := parseRemoteIP(r.RemoteAddr)
	if !peerOK {
		return false
	}
	return isTrustedProxy(peerIP, trustedProxies)
}

/*
ClientIP 返回客户端地址，拿不到时返回空串。

默认取 RemoteAddr 的 host。部署在反向代理后面时，trustProxy 为 true
才看 X-Forwarded-For，且默认按单跳代理取最右一段合法 IP。
若同时存在 CDN/网关等多跳代理，请使用 ClientIPWithTrustedProxies 传入可信代理网段列表。
*/
func ClientIP(r *http.Request, trustProxy bool) string {
	return ClientIPWithTrustedProxies(r, trustProxy, nil)
}

/*
ClientIPWithTrustedProxies 解析真实客户端 IP，兼容单跳代理与多跳可信代理链：
  - trustProxy 为 false 时始终忽略 X-Forwarded-For，只返回 RemoteAddr；
  - trustedProxies 为空时沿用单跳策略，取 X-Forwarded-For 最右一段合法 IP；
  - trustedProxies 非空时先验证直连对端（RemoteAddr）必须属于可信网段，
    再从右向左跳过所有落入可信网段的代理 IP，返回第一个非可信代理的合法客户端 IP；
    若遇到非法 IP 字符串立即放弃解析并退回 RemoteAddr，防止左侧伪造内容混入。
*/
func ClientIPWithTrustedProxies(r *http.Request, trustProxy bool, trustedProxies []netip.Prefix) string {
	ip, _ := resolveClientIP(r, trustProxy, trustedProxies)
	return ip
}

// resolveClientIP 单次解析客户端 IP 与可信代理判定，避免 observe 入口对 RemoteAddr 和 CIDR 列表做两次解析。
func resolveClientIP(r *http.Request, trustProxy bool, trustedProxies []netip.Prefix) (string, bool) {
	if r == nil {
		return "", false
	}
	peerIP, peerRaw, peerOK := parseRemoteIP(r.RemoteAddr)
	if !trustProxy {
		if peerOK {
			return formatNetIP(peerIP, peerRaw), false
		}
		return "", false
	}

	/*
		直接逆序遍历 r.Header["X-Forwarded-For"] 所有行，等价于用逗号连接后从右向左切分：
		避免 strings.Join 与 strings.Split 的切片与字符串分配。
	*/
	xffHeaders := r.Header["X-Forwarded-For"]
	if len(trustedProxies) == 0 {
		if ip, ok := rightmostForwardedIPHeaders(xffHeaders); ok {
			return ip, true
		}
		if peerOK {
			return formatNetIP(peerIP, peerRaw), true
		}
		return "", true
	}

	if !peerOK {
		return "", false
	}
	if !isTrustedProxy(peerIP, trustedProxies) {
		return formatNetIP(peerIP, peerRaw), false
	}

	var (
		leftmostValid netip.Addr
		leftmostRaw   string
		hasValid      bool
	)
	for hIdx := len(xffHeaders) - 1; hIdx >= 0; hIdx-- {
		rest := xffHeaders[hIdx]
		for {
			var part string
			comma := strings.LastIndexByte(rest, ',')
			if comma >= 0 {
				part = rest[comma+1:]
			} else {
				part = rest
			}
			field := strings.TrimSpace(part)
			if field != "" {
				ip, err := netip.ParseAddr(field)
				if err != nil {
					return formatNetIP(peerIP, peerRaw), true
				}
				ip = ip.Unmap()
				leftmostValid = ip
				leftmostRaw = field
				hasValid = true
				if !isTrustedProxy(ip, trustedProxies) {
					return formatNetIP(ip, field), true
				}
			}
			if comma < 0 {
				break
			}
			rest = rest[:comma]
		}
	}
	if hasValid {
		return formatNetIP(leftmostValid, leftmostRaw), true
	}
	return formatNetIP(peerIP, peerRaw), true
}

func parseRemoteIP(remoteAddr string) (netip.Addr, string, bool) {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, "", false
	}
	return ip.Unmap(), host, true
}

// formatNetIP 在输入文本已经与规范 IP 字符串完全一致时直接复用原子串，消除 netip.Addr.String 堆分配。
func formatNetIP(ip netip.Addr, raw string) string {
	var buf [64]byte
	b := ip.AppendTo(buf[:0])
	if string(b) == raw {
		return raw
	}
	return string(b)
}

func isTrustedProxy(ip netip.Addr, prefixes []netip.Prefix) bool {
	ip = ip.Unmap()
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func rightmostForwardedIPHeaders(headers []string) (string, bool) {
	for i := len(headers) - 1; i >= 0; i-- {
		ip, found, invalid := scanRightmostForwardedIP(headers[i])
		if invalid {
			return "", false
		}
		if found {
			return ip, true
		}
	}
	return "", false
}

/*
rightmostForwardedIP 取最右一段非空字段。
空段可以跳过（末尾多一个逗号）。遇到非 IP 立刻放弃，
不再使用它左边的值。
*/
func rightmostForwardedIP(header string) (string, bool) {
	ip, found, _ := scanRightmostForwardedIP(header)
	return ip, found
}

func scanRightmostForwardedIP(header string) (ipStr string, found bool, invalid bool) {
	rest := header
	for {
		var part string
		comma := strings.LastIndexByte(rest, ',')
		if comma >= 0 {
			part = rest[comma+1:]
		} else {
			part = rest
		}
		field := strings.TrimSpace(part)
		if field != "" {
			ip, err := netip.ParseAddr(field)
			if err != nil {
				return "", false, true
			}
			return formatNetIP(ip.Unmap(), field), true, false
		}
		if comma < 0 {
			return "", false, false
		}
		rest = rest[:comma]
	}
}
