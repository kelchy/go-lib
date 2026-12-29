package otel

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// WithPrometheus also exposes metrics for Prometheus-style scraping:
// mount PrometheusHandler on the project's HTTP server (for example at
// /metrics) and a scraper such as Grafana Alloy or Prometheus polls it.
// Scraping is metrics-only; traces still push over OTLP to the endpoint,
// so with no endpoint configured spans are created but not exported.
// With an endpoint, metrics both push and scrape.
func WithPrometheus() Option {
	return func(c *config) { c.prometheus = true }
}

// PrometheusHandler serves the metrics in Prometheus text exposition
// format for scraping. It returns a 404 handler unless the client was
// constructed WithPrometheus, so mounting it unconditionally is safe.
func (c *Client) PrometheusHandler() http.Handler {
	if c.promHandler != nil {
		return c.promHandler
	}
	return http.NotFoundHandler()
}

// newPrometheusReader builds the scrape reader and its handler on a
// private registry, so clients never share or collide in the global
// Prometheus registry. Replaced in tests to exercise the failure path.
type prometheusRegistry interface {
	prometheus.Registerer
	prometheus.Gatherer
}

var newPrometheusReader = func(registry prometheusRegistry) (sdkmetric.Reader, http.Handler, error) {
	exporter, err := otelprom.New(otelprom.WithRegisterer(registry))
	if err != nil {
		return nil, nil, err
	}
	return exporter, promhttp.HandlerFor(registry, promhttp.HandlerOpts{}), nil
}
