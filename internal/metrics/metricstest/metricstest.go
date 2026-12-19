// Package metricstest reads metrics in tests. It is only imported by test files.
package metricstest

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// Series has the value of each series. Keys look like name{label="value"}, with
// the labels sorted by name. Histograms only have their _count and _sum.
type Series map[string]float64

// Parse reads the Prometheus text format.
func Parse(t *testing.T, r io.Reader) Series {
	t.Helper()
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		t.Fatalf("Expected the Prometheus format: %v", err)
	}

	series := Series{}
	for name, family := range families {
		add(series, name, family)
	}
	return series
}

// Gather reads the metrics without a request.
func Gather(t *testing.T, m *metrics.Metrics) Series {
	t.Helper()
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	for _, family := range families {
		if _, err := expfmt.MetricFamilyToText(&text, family); err != nil {
			t.Fatal(err)
		}
	}
	return Parse(t, &text)
}

func add(series Series, name string, family *dto.MetricFamily) {
	for _, metric := range family.Metric {
		labels := make([]string, 0, len(metric.Label))
		for _, label := range metric.Label {
			labels = append(labels, fmt.Sprintf("%s=%q", label.GetName(), label.GetValue()))
		}
		slices.Sort(labels)
		suffix := ""
		if len(labels) > 0 {
			suffix = "{" + strings.Join(labels, ",") + "}"
		}

		switch family.GetType() {
		case dto.MetricType_COUNTER:
			series[name+suffix] = metric.GetCounter().GetValue()
		case dto.MetricType_GAUGE:
			series[name+suffix] = metric.GetGauge().GetValue()
		case dto.MetricType_HISTOGRAM:
			series[name+"_count"+suffix] = float64(metric.GetHistogram().GetSampleCount())
			series[name+"_sum"+suffix] = metric.GetHistogram().GetSampleSum()
		}
	}
}

// Check compares the series whose keys start with prefix.
func (s Series) Check(t *testing.T, prefix string, want Series) {
	t.Helper()
	for key, value := range s {
		if _, ok := want[key]; !ok && strings.HasPrefix(key, prefix) {
			t.Errorf("Unexpected series %s %v", key, value)
		}
	}
	for key, value := range want {
		if got, ok := s[key]; !ok || got != value {
			t.Errorf("Expected %s %v, got %v (exists: %v)", key, value, got, ok)
		}
	}
}

// Names returns the names of all metrics that m defines, also of those that
// have no series yet.
func Names(m *metrics.Metrics, prefix string) []string {
	ch := make(chan *prometheus.Desc)
	go func() {
		m.Registry().Describe(ch)
		close(ch)
	}()

	var names []string
	for desc := range ch {
		// A Desc only has its name in its text
		_, rest, _ := strings.Cut(desc.String(), `fqName: "`)
		name, _, _ := strings.Cut(rest, `"`)
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	return names
}
