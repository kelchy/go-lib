package otel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/kelchy/go-lib/common"
	"go.opentelemetry.io/otel/metric"
	collectorpb "go.opentelemetry.io/proto/slim/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/slim/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestCounterOTLPAndConcurrent(t *testing.T) {
	requests := make(chan *collectorpb.ExportMetricsServiceRequest, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" {
			t.Errorf("unexpected export path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		req := &collectorpb.ExportMetricsServiceRequest{}
		if err := proto.Unmarshal(body, req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- req
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := NewWithOptions(context.Background(), server.URL, WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()
	attrs := []common.Attr{common.StringAttr("job.type", "sync"), common.IntAttr("attempt", 2), common.BoolAttr("ready", true), common.StringAttr(common.SpanKindAttr, "client"), {Key: "skip"}}
	common.AddCounter(client, context.Background(), "jobs.completed", 2, attrs...)
	common.AddCounter(client, context.Background(), "jobs.completed", 3, attrs...)
	client.Counter(nil, "jobs.completed", -10, attrs...) //nolint:staticcheck // nil ctx is part of the API contract
	common.AddCounter(client, context.Background(), "jobs.completed", -10, attrs...)
	client.Counter(nil, "jobs.zero", 0) //nolint:staticcheck // nil ctx is part of the API contract
	client.Counter(context.Background(), "ignored", -1)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 20 {
				common.AddCounter(client, context.Background(), "jobs.completed", 1, attrs...)
				client.Counter(context.Background(), "jobs.concurrent", 1)
			}
		})
	}
	wg.Wait()
	if len(client.counters) != 3 {
		t.Fatalf("cached %d counters, want 3", len(client.counters))
	}
	if err := client.meterProvider.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	var req *collectorpb.ExportMetricsServiceRequest
	select {
	case req = <-requests:
	default:
		t.Fatal("no OTLP metrics received")
	}
	metrics := map[string]*metricspb.Sum{}
	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				metrics[m.GetName()] = m.GetSum()
			}
		}
	}
	for name, want := range map[string]int64{"jobs.completed": 645, "jobs.concurrent": 640, "jobs.zero": 0} {
		sum := metrics[name]
		if sum == nil || !sum.GetIsMonotonic() || sum.GetAggregationTemporality() != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || len(sum.GetDataPoints()) != 1 {
			t.Fatalf("%s: unexpected sum %v", name, sum)
		}
		if got := sum.GetDataPoints()[0].GetAsInt(); got != want {
			t.Fatalf("%s = %d, want %d", name, got, want)
		}
	}
	if _, ok := metrics["ignored"]; ok {
		t.Fatal("negative value created a metric")
	}
	gotAttrs := metrics["jobs.completed"].GetDataPoints()[0].GetAttributes()
	if len(gotAttrs) != 3 {
		t.Fatalf("attributes = %v", gotAttrs)
	}
	for _, attr := range gotAttrs {
		switch attr.GetKey() {
		case "job.type":
			if attr.GetValue().GetStringValue() != "sync" {
				t.Fatal(attr)
			}
		case "attempt":
			if attr.GetValue().GetIntValue() != 2 {
				t.Fatal(attr)
			}
		case "ready":
			if !attr.GetValue().GetBoolValue() {
				t.Fatal(attr)
			}
		default:
			t.Fatalf("unexpected attribute %v", attr)
		}
	}
}

func TestCounterPrometheusAndInvalidName(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	client, err := NewWithOptions(context.Background(), "", WithPrometheus(), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()
	// Capture the creation error to verify the scope as well as the return path.
	f, err := os.CreateTemp(t.TempDir(), "counter-log")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	original := os.Stderr
	func() {
		os.Stderr = f
		defer func() { os.Stderr = original }()
		client.Counter(context.Background(), "", 1)
	}()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	logged, err := io.ReadAll(f)
	if err != nil || !strings.Contains(string(logged), "OTEL_COUNTER") {
		t.Fatalf("creation error log = %s, %v", logged, err)
	}
	if len(client.counters) != 0 {
		t.Fatal("invalid instrument was cached")
	}
	common.AddCounter(client, context.Background(), "jobs.completed", 2, common.StringAttr("job.type", "sync"))
	common.AddCounter(client, context.Background(), "jobs.completed", 3, common.StringAttr("job.type", "sync"))
	code, body := scrape(t, client)
	if code != http.StatusOK || !strings.Contains(body, "# TYPE jobs_completed_total counter\n") || !regexp.MustCompile(`(?m)^jobs_completed_total\{job_type="sync"(?:,[^}\n]*)?\} 5$`).MatchString(body) {
		t.Fatalf("scrape = %d\n%s", code, body)
	}
}

type unlockedCounter struct {
	metric.Int64Counter
	client *Client
	t      *testing.T
}

func (c unlockedCounter) Add(context.Context, int64, ...metric.AddOption) {
	if !c.client.mu.TryLock() {
		c.t.Error("client mutex held during Add")
		return
	}
	c.client.mu.Unlock()
}

func TestCounterAddsWithoutLock(t *testing.T) {
	client := &Client{counters: map[string]metric.Int64Counter{}}
	client.counters["cached"] = unlockedCounter{client: client, t: t}
	client.Counter(context.Background(), "cached", 1)
}
