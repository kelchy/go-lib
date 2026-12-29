package otel

import (
	"context"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// WithExportErrorHandler reports each failed or partially rejected trace or
// metric export synchronously. Errors can contain the endpoint URL and collector
// response body: avoid credentials in URLs and treat error text as sensitive.
// This package never adds exporter header values to errors. The handler should
// return quickly and must not call Shutdown or flush providers on the same client.
// Use Counter or Histogram in the handler. Avoid starting spans there: each
// causes another export that can fail and call the handler again. Queue-full
// span drops and Prometheus scrapes are not covered. Nil preserves the default
// behavior and cache key.
// With a handler set, the first handler wins for otherwise identical options;
// function identity is not part of the singleton key.
// Export errors go only to this handler, bypassing the process-wide handler
// (which prints to stderr by default). A failed final metric export is handled
// here instead of returned by Shutdown; shutdown and context errors still return.
func WithExportErrorHandler(handler func(error)) Option {
	return func(c *config) { c.exportErrorHandler = handler }
}

type traceErrorExporter struct {
	sdktrace.SpanExporter
	handler func(error)
}

func (e traceErrorExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.SpanExporter.ExportSpans(ctx, spans)
	if err != nil {
		e.handler(err)
	}
	return nil
}

type metricErrorExporter struct {
	sdkmetric.Exporter
	handler func(error)
}

func (e metricErrorExporter) Export(ctx context.Context, metrics *metricdata.ResourceMetrics) error {
	err := e.Exporter.Export(ctx, metrics)
	if err != nil {
		e.handler(err)
	}
	return nil
}
