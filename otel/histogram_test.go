package otel

import (
	"context"
	"reflect"
	"testing"

	"github.com/kelchy/go-lib/log"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func collectHistogram(t *testing.T, name string, value float64) metricdata.Metrics {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	l, err := log.New("erroronly")
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{
		meter:      provider.Meter(scopeName),
		log:        l,
		histograms: map[string]metric.Float64Histogram{},
	}
	client.Histogram(context.Background(), name, value)
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == name {
				return m
			}
		}
	}
	t.Fatalf("metric %q not collected: %+v", name, rm)
	return metricdata.Metrics{}
}

func TestHistogramBucketsAndUnits(t *testing.T) {
	cases := []struct {
		name    string
		value   float64
		unit    string
		buckets []float64
	}{
		{"http.server.request.duration", 0.25, "s", durationBuckets},
		{"http.client.request.duration", 0.25, "s", durationBuckets},
		{"jobs.duration", 1, "s", durationBuckets},
		{"gen_ai.client.operation.duration", 3, "s", genAIDurationBuckets},
		{"gen_ai.client.token.usage", 1024, "{token}", tokenBuckets},
	}
	for _, tc := range cases {
		m := collectHistogram(t, tc.name, tc.value)
		if m.Unit != tc.unit {
			t.Errorf("%s unit = %q, want %q", tc.name, m.Unit, tc.unit)
		}
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok || len(hist.DataPoints) != 1 {
			t.Fatalf("%s data = %#v", tc.name, m.Data)
		}
		if !reflect.DeepEqual(hist.DataPoints[0].Bounds, tc.buckets) {
			t.Errorf("%s bounds = %v, want %v", tc.name, hist.DataPoints[0].Bounds, tc.buckets)
		}
	}
	// Unknown names keep SDK defaults: no unit.
	m := collectHistogram(t, "queue.depth", 3)
	if m.Unit != "" {
		t.Errorf("queue.depth unit = %q, want empty", m.Unit)
	}
}
