package httpx

import (
	"maps"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	httpRequestsMetricName = "ori_http_requests_total"
	httpDurationMetricName = "ori_http_request_duration_seconds"
	// routeUnmatched 是路由未匹配时统一的 route label 值，避免把 404 的路径写进 label。
	routeUnmatched = "unmatched"
	// methodOther 收拢未注册的 HTTP 方法，避免客户端随意构造方法把 label 撑开。
	methodOther = "other"
)

/*
默认桶从 5ms 开始，跳转通常在 1ms 内，会全落在第一个桶里，p99 看不出缓存效果。
从 0.1ms 开始按 2 倍增长，覆盖到约 13s。
*/
var durationBuckets = prometheus.ExponentialBuckets(0.0001, 2, 18)

type httpMetricKey struct {
	route  string
	method string
	status int
	stream bool
}

type httpMetricPair struct {
	counter  prometheus.Counter
	observer prometheus.Observer
}

/*
httpMetrics 持有两个进程共用的 HTTP 指标。
New 里创建并注册一次；Handler 每次只组装中间件，
不能在注册路由时重复注册，否则测试在同一个 Server 上多次调用 Handler 会 panic。

(route, method, status) 基数严格有界（已注册路由模式 + "unmatched"、6 种方法、有限状态码），
通过写时复制只读快照表缓存已绑定的 Counter/Observer，热路径零锁、零标签切片分配。
*/
type httpMetrics struct {
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	cacheMu  sync.Mutex
	cache    atomic.Pointer[map[httpMetricKey]httpMetricPair]
}

func newHTTPMetrics(registry *prometheus.Registry) *httpMetrics {
	m := &httpMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: httpRequestsMetricName,
			Help: "Total number of HTTP requests by route, method, and status.",
		}, []string{"route", "method", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    httpDurationMetricName,
			Help:    "HTTP request duration in seconds by route, method, and status.",
			Buckets: durationBuckets,
		}, []string{"route", "method", "status"}),
	}
	empty := make(map[httpMetricKey]httpMetricPair)
	m.cache.Store(&empty)
	registry.MustRegister(m.requests, m.duration)
	return m
}

func (m *httpMetrics) observe(route, method string, status int, dur time.Duration, stream bool) {
	method = methodLabel(method)
	key := httpMetricKey{route: route, method: method, status: status, stream: stream}
	cur := *m.cache.Load()
	pair, ok := cur[key]
	if !ok {
		pair = m.loadOrCreate(key)
	}
	pair.counter.Inc()
	if pair.observer != nil {
		pair.observer.Observe(dur.Seconds())
	}
}

func (m *httpMetrics) loadOrCreate(key httpMetricKey) httpMetricPair {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	cur := *m.cache.Load()
	if pair, ok := cur[key]; ok {
		return pair
	}
	statusLabel := statusCodeLabel(key.status)
	pair := httpMetricPair{
		counter: m.requests.WithLabelValues(key.route, key.method, statusLabel),
	}
	if !key.stream {
		pair.observer = m.duration.WithLabelValues(key.route, key.method, statusLabel)
	}
	next := make(map[httpMetricKey]httpMetricPair, len(cur)+1)
	maps.Copy(next, cur)
	next[key] = pair
	m.cache.Store(&next)
	return pair
}

func statusCodeLabel(status int) string {
	switch status {
	case http.StatusOK:
		return "200"
	case http.StatusCreated:
		return "201"
	case http.StatusAccepted:
		return "202"
	case http.StatusNoContent:
		return "204"
	case http.StatusMovedPermanently:
		return "301"
	case http.StatusFound:
		return "302"
	case http.StatusNotModified:
		return "304"
	case http.StatusBadRequest:
		return "400"
	case http.StatusUnauthorized:
		return "401"
	case http.StatusForbidden:
		return "403"
	case http.StatusNotFound:
		return "404"
	case http.StatusMethodNotAllowed:
		return "405"
	case http.StatusConflict:
		return "409"
	case http.StatusGone:
		return "410"
	case http.StatusRequestEntityTooLarge:
		return "413"
	case http.StatusUnprocessableEntity:
		return "422"
	case http.StatusTooManyRequests:
		return "429"
	case statusClientClosedRequest:
		return "499"
	case http.StatusInternalServerError:
		return "500"
	case http.StatusBadGateway:
		return "502"
	case http.StatusServiceUnavailable:
		return "503"
	case http.StatusGatewayTimeout:
		return "504"
	default:
		return strconv.Itoa(status)
	}
}

/*
methodLabel 把方法收成有限集合。
已注册的有 GET、HEAD、POST、PATCH、DELETE；net/http 里 GET 的模式同时匹配 HEAD，
所以 HEAD 单独留下。其余方法只会出现在未匹配的请求上，
原样做 label 会随客户端输入无限增长。
*/
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPatch, http.MethodDelete:
		return method
	default:
		return methodOther
	}
}

/*
routePattern 返回请求匹配到的路由模式；未匹配（包括 405）返回固定值。
不用 r.Pattern：timeout 在指标中间件里层用 WithContext 换过 Request，
ServeMux 只把 Pattern 写到那份副本上，外层读到的是空字符串。
mux.Handler 只查路由，不执行 handler，也不会修改请求。
*/
func routePattern(mux *http.ServeMux, r *http.Request) string {
	_, pattern := mux.Handler(r)
	if pattern == "" {
		return routeUnmatched
	}
	return pattern
}
