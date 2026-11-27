package httpx

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestNewBuildInfoCollector(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(NewBuildInfoCollector("redirector", "v1.2.3", "abc123def456", "go1.27.3"))

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	if len(families) != 1 {
		t.Fatalf("metric families = %d, want 1", len(families))
	}
	mf := families[0]
	if mf.GetName() != buildInfoMetricName {
		t.Fatalf("metric name = %q, want %q", mf.GetName(), buildInfoMetricName)
	}
	metrics := mf.GetMetric()
	if len(metrics) != 1 {
		t.Fatalf("metrics len = %d, want 1", len(metrics))
	}
	if got := metrics[0].GetGauge().GetValue(); got != 1 {
		t.Fatalf("gauge value = %v, want 1", got)
	}

	gotLabels := make(map[string]string, len(metrics[0].GetLabel()))
	for _, lp := range metrics[0].GetLabel() {
		gotLabels[lp.GetName()] = lp.GetValue()
	}
	wantLabels := map[string]string{
		"service":    "redirector",
		"version":    "v1.2.3",
		"commit":     "abc123def456",
		"go_version": "go1.27.3",
	}
	if len(gotLabels) != len(wantLabels) {
		t.Fatalf("labels = %v, want %v", gotLabels, wantLabels)
	}
	for k, want := range wantLabels {
		if gotLabels[k] != want {
			t.Errorf("label %q = %q, want %q", k, gotLabels[k], want)
		}
	}
}
