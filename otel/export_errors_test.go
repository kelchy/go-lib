package otel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	otelapi "go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	metricspb "go.opentelemetry.io/proto/slim/otlp/collector/metrics/v1"
	tracepb "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

type failingTraceExporter struct {
	sdktrace.SpanExporter
	err error
}

func (e failingTraceExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return e.err
}

type failingMetricExporter struct {
	sdkmetric.Exporter
	err error
}

func (e failingMetricExporter) Export(context.Context, *metricdata.ResourceMetrics) error {
	return e.err
}

func TestExportErrorIdentity(t *testing.T) {
	original := &net.OpError{Op: "test", Err: errors.New("sentinel")}
	wrapped := fmt.Errorf("export: %w", original)
	for _, err := range []error{nil, wrapped} {
		calls := 0
		handler := func(got error) {
			calls++
			if got != err {
				t.Fatal("handler error changed")
			}
		}
		results := []error{
			(traceErrorExporter{failingTraceExporter{err: err}, handler}).ExportSpans(context.Background(), nil),
			(metricErrorExporter{failingMetricExporter{err: err}, handler}).Export(context.Background(), nil),
		}
		for _, got := range results {
			if got != err {
				t.Fatal("returned error changed")
			}
			if err != nil {
				var op *net.OpError
				if !errors.Is(got, original) || !errors.As(got, &op) {
					t.Fatal("error chain changed")
				}
			}
		}
		want := 0
		if err != nil {
			want = 2
		}
		if calls != want {
			t.Fatalf("calls=%d", calls)
		}
	}
}

func TestRealExportErrors(t *testing.T) {
	const secret = "header-secret-never-in-error"
	for _, mode := range []string{"success", "reject", "partial", "refused"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != secret {
					t.Error("missing header")
				}
				if mode == "reject" {
					w.WriteHeader(400)
					_, _ = w.Write([]byte("collector rejection"))
					return
				}
				w.Header().Set("Content-Type", "application/x-protobuf")
				if mode == "partial" {
					if strings.HasSuffix(r.URL.Path, "traces") {
						body, _ := proto.Marshal(&tracepb.ExportTraceServiceResponse{PartialSuccess: &tracepb.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: "partial rejection"}})
						_, _ = w.Write(body)
					} else {
						body, _ := proto.Marshal(&metricspb.ExportMetricsServiceResponse{PartialSuccess: &metricspb.ExportMetricsPartialSuccess{RejectedDataPoints: 1, ErrorMessage: "partial rejection"}})
						_, _ = w.Write(body)
					}
				}
			}))
			defer server.Close()
			if mode == "refused" {
				server.Close()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			headers := map[string]string{"Authorization": secret}
			te, err := newTraceExporter(ctx, server.URL, headers)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = te.Shutdown(context.Background()) }()
			me, err := newMetricExporter(ctx, server.URL, headers)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = me.Shutdown(context.Background()) }()
			calls := 0
			handler := func(err error) {
				calls++
				if strings.Contains(err.Error(), secret) {
					t.Fatal("header leaked", err)
				}
				if mode == "reject" && !strings.Contains(err.Error(), "collector rejection") {
					t.Fatal("response body missing", err)
				}
			}
			spans := []sdktrace.ReadOnlySpan{(tracetest.SpanStub{Name: "test", StartTime: time.Now(), EndTime: time.Now()}).Snapshot()}
			errs := []error{(traceErrorExporter{te, handler}).ExportSpans(ctx, spans), (metricErrorExporter{me, handler}).Export(ctx, &metricdata.ResourceMetrics{})}
			for _, err := range errs {
				if (err == nil) != (mode == "success") {
					t.Fatalf("mode %s: %v", mode, err)
				}
			}
			want := 2
			if mode == "success" {
				want = 0
			}
			if calls != want {
				t.Fatalf("calls=%d want %d", calls, want)
			}
		})
	}
}

func TestExportHandlerBuildCacheAndReentry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400) }))
	defer server.Close()
	oldHandler := otelapi.GetErrorHandler()
	defer otelapi.SetErrorHandler(oldHandler)
	otelapi.SetErrorHandler(&testGlobalHandler{})
	installed := otelapi.GetErrorHandler()
	var calls atomic.Int64
	var client *Client
	handler := func(error) {
		calls.Add(1)
		if !clientsMu.TryLock() {
			t.Error("clientsMu held in handler")
		} else {
			clientsMu.Unlock()
		}
		client.Counter(context.Background(), "export.errors", 1)
		client.Histogram(context.Background(), "export.duration", 1)
		_, span := client.Start(context.Background(), "handler")
		span.End()
	}
	var err error
	client, err = NewWithOptions(context.Background(), server.URL, WithLogger("empty"), WithExportErrorHandler(handler))
	if err != nil {
		t.Fatal(err)
	}
	if otelapi.GetErrorHandler() != installed {
		t.Fatal("global handler replaced")
	}
	again, err := NewWithOptions(context.Background(), server.URL, WithLogger("empty"), WithExportErrorHandler(func(error) { t.Error("second handler used") }))
	if err != nil || again != client {
		t.Fatal("handler cache mismatch", err)
	}
	cfg := config{}
	key := cacheKey("endpoint", cfg)
	WithExportErrorHandler(nil)(&cfg)
	if cacheKey("endpoint", cfg) != key {
		t.Fatal("nil changed key")
	}
	WithExportErrorHandler(handler)(&cfg)
	if cacheKey("endpoint", cfg) == key {
		t.Fatal("handler missing from key")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 3 {
			_, span := client.Start(context.Background(), "operation")
			span.End()
			client.Counter(context.Background(), "operations", 1)
			_ = client.tracerProvider.ForceFlush(context.Background())
			_ = client.meterProvider.ForceFlush(context.Background())
		}
		_ = client.Shutdown(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reentrant handler deadlocked")
	}
	if n := calls.Load(); n < 6 || n > 10 {
		t.Fatalf("unbounded or missing handler calls: %d", n)
	}
}

func TestNoHandlerExportersAndIsolation(t *testing.T) {
	oldTrace, oldMetric := newTraceExporter, newMetricExporter
	defer func() { newTraceExporter = oldTrace; newMetricExporter = oldMetric }()
	var calls [3]atomic.Int64
	for i := range 3 {
		sentinel := fmt.Errorf("client %d", i)
		newTraceExporter = func(context.Context, string, map[string]string) (sdktrace.SpanExporter, error) {
			return &identityTraceExporter{err: sentinel}, nil
		}
		newMetricExporter = func(context.Context, string, map[string]string) (sdkmetric.Exporter, error) {
			return &identityMetricExporter{err: sentinel}, nil
		}
		opts := []Option{WithLogger("empty")}
		if i > 0 {
			opts = append(opts, WithExportErrorHandler(func(err error) {
				if err != sentinel {
					t.Error("other client error")
				}
				calls[i].Add(1)
			}))
		}
		c, err := NewWithOptions(context.Background(), fmt.Sprintf("http://example.invalid/%d", i), opts...)
		if err != nil {
			t.Fatal(err)
		}
		_, s := c.Start(context.Background(), "span")
		s.End()
		c.Counter(context.Background(), "counter", 1)
		_ = c.tracerProvider.ForceFlush(context.Background())
		_ = c.meterProvider.ForceFlush(context.Background())
		_ = c.Shutdown(context.Background())
	}
	if calls[0].Load() != 0 || calls[1].Load() < 2 || calls[2].Load() < 2 {
		t.Fatal("isolation failed")
	}
}

type identityTraceExporter struct{ err error }

func (e *identityTraceExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return e.err
}
func (*identityTraceExporter) Shutdown(context.Context) error { return nil }

type identityMetricExporter struct{ err error }

func (e *identityMetricExporter) Export(context.Context, *metricdata.ResourceMetrics) error {
	return e.err
}
func (*identityMetricExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}
func (*identityMetricExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}
func (*identityMetricExporter) ForceFlush(context.Context) error { return nil }
func (*identityMetricExporter) Shutdown(context.Context) error   { return nil }

type testGlobalHandler struct{}

func (*testGlobalHandler) Handle(error) {}
