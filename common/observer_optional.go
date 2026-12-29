package common

import "context"

// CounterObserver is an optional Observer capability for monotonic integer
// counters. Implementations must accept nil contexts, as Histogram does.
// Use AddCounter to support observers that only implement Observer.
type CounterObserver interface {
	Counter(ctx context.Context, name string, value int64, attrs ...Attr)
}

// AddCounter adds a nonnegative value when obs supports CounterObserver.
// Negative values and unsupported or nil observers are ignored. Metric names
// and attributes must be caller-controlled, low-cardinality values, never errors.
func AddCounter(obs Observer, ctx context.Context, name string, value int64, attrs ...Attr) {
	if value < 0 {
		return
	}
	if counter, ok := obs.(CounterObserver); ok {
		counter.Counter(ctx, name, value, attrs...)
	}
}

// SpanStatus is a bounded outcome, independent of exception recording.
type SpanStatus uint8

const (
	// SpanStatusUnset leaves the outcome unspecified.
	SpanStatusUnset SpanStatus = iota
	// SpanStatusSuccess marks successful work.
	SpanStatusSuccess
	// SpanStatusFailure marks failed work without recording an error event.
	SpanStatusFailure
)

// StatusSpan is an optional Span capability. SetStatus must only update status;
// it must not record exceptions, error text, attributes, labels or logs.
// Use SetSpanStatus to validate status and support legacy spans.
type StatusSpan interface {
	SetStatus(status SpanStatus)
}

// SetSpanStatus updates spans supporting StatusSpan. Unknown status values and
// unsupported or nil spans are ignored. It never calls RecordError.
func SetSpanStatus(span Span, status SpanStatus) {
	if status > SpanStatusFailure {
		return
	}
	if target, ok := span.(StatusSpan); ok {
		target.SetStatus(status)
	}
}

// Counter discards the value.
func (NoopObserver) Counter(_ context.Context, _ string, _ int64, _ ...Attr) {}

// SetStatus discards the status.
func (NoopSpan) SetStatus(_ SpanStatus) {}
