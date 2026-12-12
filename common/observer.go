package common

import "context"

// Attr is one key/value attribute attached to a span or metric. Value
// should be a string, bool, integer, float, or a slice of one of those;
// observers convert anything else to its string form.
type Attr struct {
	Key   string
	Value interface{}
}

// StringAttr builds a string attribute.
func StringAttr(key, value string) Attr { return Attr{Key: key, Value: value} }

// IntAttr builds an integer attribute.
func IntAttr(key string, value int) Attr { return Attr{Key: key, Value: value} }

// BoolAttr builds a boolean attribute.
func BoolAttr(key string, value bool) Attr { return Attr{Key: key, Value: value} }

// FloatAttr builds a float attribute.
func FloatAttr(key string, value float64) Attr { return Attr{Key: key, Value: value} }

// SpanKindAttr is the reserved attribute key naming the span kind:
// "client", "server", "producer", "consumer" or "internal" (the default).
// Observers consume it instead of recording it as an attribute.
const SpanKindAttr = "otel.span.kind"

// Span is one unit of observed work. End must be called exactly once;
// implementations make repeated calls harmless.
type Span interface {
	SetAttributes(attrs ...Attr)
	RecordError(err error)
	End()
}

// Observer is the observability contract core packages plug into. It has
// no OpenTelemetry dependency: the otel module's singleton implements it,
// and packages default to NoopObserver when no observer is configured, so
// projects that do not want telemetry import nothing extra.
type Observer interface {
	// Start begins a span and returns a context carrying it, so nested
	// work parents correctly. ctx can be nil.
	Start(ctx context.Context, name string, attrs ...Attr) (context.Context, Span)
	// Histogram records one value for a named histogram metric.
	// ctx can be nil.
	Histogram(ctx context.Context, name string, value float64, attrs ...Attr)
}

// NoopObserver discards all telemetry. It is the default everywhere.
type NoopObserver struct{}

// Start returns ctx unchanged (background when nil) and a no-op span.
func (NoopObserver) Start(ctx context.Context, _ string, _ ...Attr) (context.Context, Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return ctx, NoopSpan{}
}

// Histogram discards the value.
func (NoopObserver) Histogram(_ context.Context, _ string, _ float64, _ ...Attr) {}

// NoopSpan discards everything.
type NoopSpan struct{}

// SetAttributes discards the attributes.
func (NoopSpan) SetAttributes(_ ...Attr) {}

// RecordError discards the error.
func (NoopSpan) RecordError(_ error) {}

// End does nothing.
func (NoopSpan) End() {}
