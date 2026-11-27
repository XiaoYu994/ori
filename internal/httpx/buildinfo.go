package httpx

import "github.com/prometheus/client_golang/prometheus"

const buildInfoMetricName = "shortlink_build_info"

/*
NewBuildInfoCollector 注册当前进程的构建元数据指标 shortlink_build_info（常值 1）。
调用方从 buildinfo.Current() 传入字段，避免 httpx 反向依赖业务或版本细节包。
*/
func NewBuildInfoCollector(service, version, commit, goVersion string) prometheus.Collector {
	g := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: buildInfoMetricName,
		Help: "Build metadata of the shortlink process.",
		ConstLabels: prometheus.Labels{
			"service":    service,
			"version":    version,
			"commit":     commit,
			"go_version": goVersion,
		},
	})
	g.Set(1)
	return g
}
