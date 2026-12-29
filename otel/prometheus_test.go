package otel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/common"
	"github.com/prometheus/client_golang/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

func scrape(t *testing.T, client *Client) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	client.PrometheusHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Code, rec.Body.String()
}

func TestPrometheusScrapeOnly(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TOKEN", "")
	client, err := NewWithOptions(context.Background(), "",
		WithServiceName("scrape-svc"), WithPrometheus(), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()
	if client.Endpoint != "" {
		t.Fatalf("endpoint = %q, want empty", client.Endpoint)
	}
	// Same options share the singleton; without the option it is a
	// different client (and still needs an endpoint).
	again, err := NewWithOptions(context.Background(), "",
		WithServiceName("scrape-svc"), WithPrometheus(), WithLogger("erroronly"))
	if err != nil || again != client {
		t.Fatalf("singleton not shared: %p vs %p, %v", again, client, err)
	}
	if _, err := NewWithOptions(context.Background(), "", WithServiceName("scrape-svc")); err == nil {
		t.Fatal("empty endpoint without WithPrometheus must fail")
	}

	ctx, span := client.Start(context.Background(), "op")
	span.End()
	client.Histogram(ctx, "http.server.request.duration", 0.25,
		common.StringAttr("http.request.method", "GET"))

	code, body := scrape(t, client)
	if code != http.StatusOK {
		t.Fatalf("scrape status = %d, body %s", code, body)
	}
	if !strings.Contains(body, "http_server_request_duration") {
		t.Fatalf("scrape body missing histogram:\n%s", body)
	}
	if !strings.Contains(body, "scrape-svc") {
		t.Fatalf("scrape body missing service name:\n%s", body)
	}
}

func TestPrometheusWithEndpointAndDisabled(t *testing.T) {
	col := &collector{}
	server := httptest.NewServer(http.HandlerFunc(col.handler))
	defer server.Close()

	both, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("both-svc"), WithPrometheus(), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = both.Shutdown(context.Background()) }()
	both.Histogram(context.Background(), "jobs.duration", 1)
	if code, body := scrape(t, both); code != http.StatusOK || !strings.Contains(body, "jobs_duration") {
		t.Fatalf("scrape = %d\n%s", code, body)
	}

	pushOnly, err := NewWithOptions(context.Background(), server.URL,
		WithServiceName("push-svc"), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pushOnly.Shutdown(context.Background()) }()
	if code, _ := scrape(t, pushOnly); code != http.StatusNotFound {
		t.Fatalf("disabled handler status = %d, want 404", code)
	}
}

func TestPrometheusReaderError(t *testing.T) {
	orig := newPrometheusReader
	defer func() { newPrometheusReader = orig }()
	newPrometheusReader = func(_ prometheusRegistry) (sdkmetric.Reader, http.Handler, error) {
		return nil, nil, errors.New("registry boom")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	if _, err := NewWithOptions(context.Background(), "",
		WithServiceName("err-svc"), WithPrometheus(), WithLogger("erroronly")); err == nil {
		t.Fatal("expected reader error")
	}
	// The real factory surfaces a registry registration failure.
	if _, _, err := orig(failingRegistry{prometheus.NewRegistry()}); err == nil {
		t.Fatal("expected registration error")
	}
}

type failingRegistry struct{ *prometheus.Registry }

func (failingRegistry) Register(prometheus.Collector) error {
	return errors.New("register boom")
}
