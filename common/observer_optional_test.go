package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"testing"
)

// These implementations deliberately have only the original method sets.
type legacyObserver struct{ span legacySpan }

func (o *legacyObserver) Start(ctx context.Context, _ string, _ ...Attr) (context.Context, Span) {
	return ctx, &o.span
}
func (*legacyObserver) Histogram(context.Context, string, float64, ...Attr) {}

type legacySpan struct {
	errors []error
	attrs  []Attr
	ends   int
}

func (s *legacySpan) SetAttributes(attrs ...Attr) { s.attrs = append(s.attrs, attrs...) }
func (s *legacySpan) RecordError(err error)       { s.errors = append(s.errors, err) }
func (s *legacySpan) End()                        { s.ends++ }

type counterCall struct {
	ctx   context.Context
	name  string
	value int64
	attrs []Attr
}

type counterObserver struct {
	legacyObserver
	calls []counterCall
}

func (o *counterObserver) Counter(ctx context.Context, name string, value int64, attrs ...Attr) {
	o.calls = append(o.calls, counterCall{ctx, name, value, attrs})
}

type statusSpan struct {
	legacySpan
	statuses []SpanStatus
}

func (s *statusSpan) SetStatus(status SpanStatus) { s.statuses = append(s.statuses, status) }

var (
	_ Observer        = (*legacyObserver)(nil)
	_ Span            = (*legacySpan)(nil)
	_ CounterObserver = NoopObserver{}
	_ StatusSpan      = NoopSpan{}
)

func TestAddCounter(t *testing.T) {
	obs := &counterObserver{}
	ctx := context.Background()
	attrs := []Attr{StringAttr("operation", "read")}
	AddCounter(obs, nil, "operations", 2, attrs...)
	AddCounter(obs, ctx, "operations", 3, attrs...)
	AddCounter(obs, ctx, "operations", 0)
	AddCounter(obs, ctx, "operations", -1)
	want := []counterCall{{nil, "operations", 2, attrs}, {ctx, "operations", 3, attrs}, {ctx, "operations", 0, nil}}
	if !reflect.DeepEqual(obs.calls, want) {
		t.Fatalf("calls = %+v; want %+v", obs.calls, want)
	}
	var total int64
	for _, call := range obs.calls {
		total += call.value
	}
	if total != 5 {
		t.Fatalf("total = %d; want 5", total)
	}
}

func TestOptionalLegacyAndNoop(t *testing.T) {
	legacy := &legacyObserver{}
	ctx := context.Background()
	returned, span := legacy.Start(ctx, "operation")
	if returned != ctx {
		t.Fatal("legacy context changed")
	}
	for _, obs := range []Observer{nil, legacy, NoopObserver{}} {
		AddCounter(obs, nil, "operations", 1)
	}
	for _, target := range []Span{nil, span, NoopSpan{}} {
		for _, status := range []SpanStatus{SpanStatusUnset, SpanStatusSuccess, SpanStatusFailure, 255} {
			SetSpanStatus(target, status)
		}
	}
	legacy.Histogram(ctx, "duration", 1)
	err := errors.New("explicit error")
	span.RecordError(err)
	span.SetAttributes(BoolAttr("cached", true))
	span.End()
	if !reflect.DeepEqual(legacy.span.errors, []error{err}) || legacy.span.ends != 1 || len(legacy.span.attrs) != 1 {
		t.Fatalf("legacy behavior changed: %+v", legacy.span)
	}
}

func TestSpanStatusBoundedAndPrivate(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	span := &statusSpan{}
	obs := &counterObserver{}
	const secret = "sentinel-private-error-text"
	err := errors.New(secret)
	// A caller can mark the failed operation without passing err to telemetry.
	if err != nil {
		SetSpanStatus(span, SpanStatusFailure)
		AddCounter(obs, nil, "operations", 1)
	}
	SetSpanStatus(span, SpanStatusSuccess)
	SetSpanStatus(span, SpanStatusUnset)
	for value := 3; value <= 255; value++ {
		SetSpanStatus(span, SpanStatus(value))
	}
	want := []SpanStatus{SpanStatusFailure, SpanStatusSuccess, SpanStatusUnset}
	if !reflect.DeepEqual(span.statuses, want) {
		t.Fatalf("statuses = %v; want %v", span.statuses, want)
	}
	if len(span.errors) != 0 || len(span.attrs) != 0 || logs.Len() != 0 {
		t.Fatal("status produced error events, attributes or logs")
	}
	if strings.Contains(fmt.Sprintf("%+v %+v %+v %s", obs.calls, span.statuses, span.attrs, logs.String()), secret) {
		t.Fatal("sentinel leaked to telemetry")
	}
	// Explicit error recording remains available and preserves the exact error.
	span.RecordError(err)
	if len(span.errors) != 1 || span.errors[0] != err {
		t.Fatal("explicit error recording changed")
	}
}
