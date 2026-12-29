package otel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kelchy/go-lib/common"
	otelapi "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type collector struct {
	mu      sync.Mutex
	paths   []string
	headers []http.Header
}

func (c *collector) handler(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.paths = append(c.paths, r.URL.Path)
	c.headers = append(c.headers, r.Header.Clone())
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (c *collector) seen(path string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.paths {
		if p == path {
			return true
		}
	}
	return false
}

func TestSingletonAndExport(t *testing.T) {
	col := &collector{}
	server := httptest.NewServer(http.HandlerFunc(col.handler))
	defer server.Close()

	client, err := NewWithOptions(nil, server.URL, //nolint:staticcheck // nil ctx is part of the API contract
		WithServiceName("svc"),
		WithServiceVersion("1.2.3"),
		WithHeaders(map[string]string{"Authorization": "Basic abc"}),
		WithSampleRatio(1),
		WithResourceAttributes(map[string]interface{}{"env": "test", "skip": nil}),
		WithLogger("erroronly"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if client.Endpoint != server.URL || client.ServiceName != "svc" {
		t.Fatalf("unexpected client %+v", client)
	}
	again, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("svc"),
		WithServiceVersion("1.2.3"),
		WithHeaders(map[string]string{"Authorization": "Basic abc"}),
		WithResourceAttributes(map[string]interface{}{"env": "test", "skip": nil}),
		WithLogger("erroronly"),
	)
	if err != nil || again != client {
		t.Fatalf("singleton not shared: %p vs %p, %v", again, client, err)
	}
	other, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("svc"),
		WithHeaders(map[string]string{"Authorization": "Basic xyz"}),
		WithLogger("erroronly"),
	)
	if err != nil || other == client {
		t.Fatal("different credentials must not share a singleton")
	}
	defer func() { _ = other.Shutdown(context.Background()) }()

	ctx, span := client.Start(nil, "chat model", //nolint:staticcheck // nil ctx is part of the API contract
		common.StringAttr(common.SpanKindAttr, "client"),
		common.StringAttr("gen_ai.operation.name", "chat"),
	)
	span.SetAttributes(common.IntAttr("gen_ai.usage.input_tokens", 10))
	span.RecordError(nil)
	span.RecordError(errors.New("boom"))
	span.End()
	span.End() // idempotent
	client.Histogram(ctx, "gen_ai.client.token.usage", 10, common.StringAttr("gen_ai.token.type", "input"))
	client.Histogram(nil, "gen_ai.client.token.usage", 5) //nolint:staticcheck // nil ctx is part of the API contract

	if client.Tracer("") == nil || client.Tracer("custom") == nil {
		t.Fatal("Tracer must return a tracer")
	}
	if client.Meter("") == nil || client.Meter("custom") == nil {
		t.Fatal("Meter must return a meter")
	}

	if err := client.Shutdown(nil); err != nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal(err)
	}
	if err := client.Shutdown(context.Background()); err != nil {
		t.Fatal("second Shutdown must be a no-op")
	}
	if !col.seen("/v1/traces") || !col.seen("/v1/metrics") {
		t.Fatalf("collector paths = %v", col.paths)
	}
	foundAuth := false
	for _, h := range col.headers {
		if h.Get("Authorization") == "Basic abc" {
			foundAuth = true
		}
	}
	if !foundAuth {
		t.Fatal("Authorization header not sent")
	}

	// After Shutdown the cache entry is gone: a fresh client is built.
	fresh, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("svc"),
		WithServiceVersion("1.2.3"),
		WithHeaders(map[string]string{"Authorization": "Basic abc"}),
		WithResourceAttributes(map[string]interface{}{"env": "test", "skip": nil}),
		WithLogger("erroronly"),
	)
	if err != nil || fresh == client {
		t.Fatal("expected a fresh client after Shutdown")
	}
	_ = fresh.Shutdown(context.Background())
}

func TestNewAndNewContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_SERVICE_NAME", "env-svc")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Basic env, X-Extra=1")
	t.Setenv("OTEL_EXPORTER_OTLP_TOKEN", "")

	client, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if client.ServiceName != "env-svc" {
		t.Fatalf("service name = %q", client.ServiceName)
	}
	same, err := NewContext(context.Background(), "")
	if err != nil || same != client {
		t.Fatal("NewContext must return the same singleton")
	}
	_ = client.Shutdown(context.Background())
}

func TestDefaultsAndGlobal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")

	client, err := NewWithOptions(context.Background(), server.URL, WithGlobal(), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	if client.ServiceName != "unknown_service" {
		t.Fatalf("service name = %q", client.ServiceName)
	}
	if otelapi.GetTracerProvider() == nil || otelapi.GetMeterProvider() == nil {
		t.Fatal("global providers must be set")
	}
	_ = client.Shutdown(context.Background())
}

func TestTokenHeader(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Basic from-headers,X-Other=1")
	t.Setenv("OTEL_EXPORTER_OTLP_TOKEN", "dGVzdA==")
	headers, err := mergeHeaders(nil)
	if err != nil || headers["Authorization"] != "Basic dGVzdA==" || headers["X-Other"] != "1" {
		t.Fatalf("headers = %v, %v", headers, err)
	}
	headers, err = mergeHeaders(map[string]string{"Authorization": "Basic override"})
	if err != nil || headers["Authorization"] != "Basic override" {
		t.Fatalf("option override headers = %v, %v", headers, err)
	}
	t.Setenv("OTEL_EXPORTER_OTLP_TOKEN", "  ")
	headers, err = mergeHeaders(nil)
	if err != nil || headers["Authorization"] != "Basic from-headers" {
		t.Fatalf("blank token headers = %v, %v", headers, err)
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := NewWithOptions(context.Background(), "not-a-url"); err == nil {
		t.Fatal("expected endpoint error")
	}
	if _, err := NewWithOptions(context.Background(), "ftp://example.com"); err == nil {
		t.Fatal("expected scheme error")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	if _, err := New(""); err == nil {
		t.Fatal("expected empty endpoint error")
	}
	if _, err := NewWithOptions(context.Background(), "https://example.com", WithSampleRatio(2)); err == nil {
		t.Fatal("expected sample ratio error")
	}
	if _, err := NewWithOptions(context.Background(), "https://example.com", WithSampleRatio(-1)); err == nil {
		t.Fatal("expected sample ratio error")
	}
	if _, err := NewWithOptions(context.Background(), "https://example.com", WithLogger("bogus")); err == nil {
		t.Fatal("expected logger error")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "no-equals-sign")
	if _, err := NewWithOptions(context.Background(), "https://example.com"); err == nil {
		t.Fatal("expected header parse error")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "=value")
	if _, err := NewWithOptions(context.Background(), "https://example.com"); err == nil {
		t.Fatal("expected header key error")
	}
}

func TestExporterErrors(t *testing.T) {
	origTrace, origMetric := newTraceExporter, newMetricExporter
	defer func() { newTraceExporter, newMetricExporter = origTrace, origMetric }()

	newTraceExporter = func(_ context.Context, _ string, _ map[string]string) (sdktrace.SpanExporter, error) {
		return nil, errors.New("trace exporter down")
	}
	if _, err := NewWithOptions(context.Background(), "https://trace-fail.example.com"); err == nil ||
		!strings.Contains(err.Error(), "trace exporter down") {
		t.Fatalf("err = %v", err)
	}

	newTraceExporter = origTrace
	newMetricExporter = func(_ context.Context, _ string, _ map[string]string) (sdkmetric.Exporter, error) {
		return nil, errors.New("metric exporter down")
	}
	if _, err := NewWithOptions(context.Background(), "https://metric-fail.example.com"); err == nil ||
		!strings.Contains(err.Error(), "metric exporter down") {
		t.Fatalf("err = %v", err)
	}
}

type stringer struct{}

func (stringer) String() string { return "stringer-value" }

func TestToKeyValue(t *testing.T) {
	cases := []struct {
		value interface{}
		want  attribute.Value
		ok    bool
	}{
		{nil, attribute.Value{}, false},
		{"s", attribute.StringValue("s"), true},
		{true, attribute.BoolValue(true), true},
		{3, attribute.IntValue(3), true},
		{int32(3), attribute.Int64Value(3), true},
		{int64(3), attribute.Int64Value(3), true},
		{uint(3), attribute.Int64Value(3), true},
		{uint64(3), attribute.Int64Value(3), true},
		{float32(1.5), attribute.Float64Value(1.5), true},
		{1.5, attribute.Float64Value(1.5), true},
		{[]string{"a"}, attribute.StringSliceValue([]string{"a"}), true},
		{[]bool{true}, attribute.BoolSliceValue([]bool{true}), true},
		{[]int{1}, attribute.IntSliceValue([]int{1}), true},
		{[]int64{1}, attribute.Int64SliceValue([]int64{1}), true},
		{[]float64{1}, attribute.Float64SliceValue([]float64{1}), true},
		{stringer{}, attribute.StringValue("stringer-value"), true},
		{struct{ X int }{1}, attribute.StringValue("{1}"), true},
	}
	for _, tc := range cases {
		kv, ok := toKeyValue(common.Attr{Key: "k", Value: tc.value})
		if ok != tc.ok {
			t.Fatalf("value %#v ok = %v, want %v", tc.value, ok, tc.ok)
		}
		if ok && kv.Value != tc.want {
			t.Fatalf("value %#v = %v, want %v", tc.value, kv.Value, tc.want)
		}
	}
}

func TestSpanKinds(t *testing.T) {
	cases := map[string]trace.SpanKind{
		"client":   trace.SpanKindClient,
		"server":   trace.SpanKindServer,
		"producer": trace.SpanKindProducer,
		"consumer": trace.SpanKindConsumer,
		"internal": trace.SpanKindInternal,
		"bogus":    trace.SpanKindInternal,
	}
	for name, want := range cases {
		if got := spanKind(name); got != want {
			t.Fatalf("spanKind(%q) = %v, want %v", name, got, want)
		}
	}
	kvs, kind := toKeyValues([]common.Attr{
		common.StringAttr(common.SpanKindAttr, "server"),
		common.StringAttr("k", "v"),
		{Key: "skip", Value: nil},
	})
	if kind != trace.SpanKindServer || len(kvs) != 1 {
		t.Fatalf("kvs = %v kind = %v", kvs, kind)
	}
}

func TestSignalEndpoint(t *testing.T) {
	cases := map[string]string{
		"https://example.com/otlp":            "https://example.com/otlp/v1/traces",
		"https://example.com/otlp/":           "https://example.com/otlp/v1/traces",
		"https://example.com/otlp/v1/traces":  "https://example.com/otlp/v1/traces",
		"https://example.com/otlp/v1/metrics": "https://example.com/otlp/v1/metrics/v1/traces",
	}
	for in, want := range cases {
		if got := signalEndpoint(in, "traces"); got != want {
			t.Fatalf("signalEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHistogramInvalidNameAndShutdownError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("svc"), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	client.Histogram(context.Background(), "", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := client.Shutdown(ctx); err == nil {
		t.Fatal("expected shutdown error with cancelled context")
	}
}
