package otel

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	otelapi "go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type channelErrorHandler struct{ errors chan error }

func (h *channelErrorHandler) Handle(err error) { h.errors <- err }

func TestExportTakeoverBackgroundAndShutdown(t *testing.T) {
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "10")
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "10")
	oldGlobal := otelapi.GetErrorHandler()
	defer otelapi.SetErrorHandler(oldGlobal)
	global := &channelErrorHandler{make(chan error, 1000)}
	otelapi.SetErrorHandler(global)
	oldTrace, oldMetric := newTraceExporter, newMetricExporter
	defer func() { newTraceExporter = oldTrace; newMetricExporter = oldMetric }()
	newTraceExporter = func(context.Context, string, map[string]string) (sdktrace.SpanExporter, error) {
		return &identityTraceExporter{err: errors.New("trace failed")}, nil
	}
	newMetricExporter = func(context.Context, string, map[string]string) (sdkmetric.Exporter, error) {
		return &identityMetricExporter{err: errors.New("metric failed")}, nil
	}
	local := make(chan error, 1000)
	makeClient := func(name string, opts ...Option) *Client {
		t.Helper()
		opts = append(opts, WithServiceName(name), WithLogger("empty"))
		c, err := NewWithOptions(context.Background(), "http://example.invalid", opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
		return c
	}
	c := makeClient("handled", WithExportErrorHandler(func(err error) { local <- err }))
	_, s := c.Start(context.Background(), "background")
	s.End()
	c.Counter(context.Background(), "work", 1)
	// Both timers run through the real SDK background loops.
	seenTrace, seenMetric := false, false
	for !seenTrace || !seenMetric {
		select {
		case err := <-local:
			seenTrace = seenTrace || strings.Contains(err.Error(), "trace")
			seenMetric = seenMetric || strings.Contains(err.Error(), "metric")
		case <-time.After(3 * time.Second):
			t.Fatal("background export missing")
		}
	}
	select {
	case err := <-global.errors:
		t.Fatalf("handled export leaked: %v", err)
	default:
	}
	other := makeClient("unhandled")
	_, s = other.Start(context.Background(), "background")
	s.End()
	other.Counter(context.Background(), "work", 1)
	seenTrace, seenMetric = false, false
	for !seenTrace || !seenMetric {
		select {
		case err := <-global.errors:
			seenTrace = seenTrace || strings.Contains(err.Error(), "trace")
			seenMetric = seenMetric || strings.Contains(err.Error(), "metric")
		case <-time.After(3 * time.Second):
			t.Fatal("unhandled export missing")
		}
	}
	if err := other.Shutdown(context.Background()); err == nil {
		t.Fatal("unhandled final metric failure missing")
	}
	if err := c.Shutdown(context.Background()); err != nil {
		t.Fatalf("handled shutdown: %v", err)
	}
}

type shutdownMetricExporter struct {
	identityMetricExporter
	shutdownErr error
}

func (e *shutdownMetricExporter) Shutdown(context.Context) error { return e.shutdownErr }

func TestExportTakeoverFinalAndShutdownErrors(t *testing.T) {
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "60000")
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "60000")
	oldGlobal := otelapi.GetErrorHandler()
	defer otelapi.SetErrorHandler(oldGlobal)
	global := &channelErrorHandler{make(chan error, 100)}
	otelapi.SetErrorHandler(global)
	oldTrace, oldMetric := newTraceExporter, newMetricExporter
	defer func() { newTraceExporter = oldTrace; newMetricExporter = oldMetric }()
	shutdownErr := errors.New("shutdown failed")
	for _, mode := range []string{"final", "shutdown", "expired"} {
		t.Run(mode, func(t *testing.T) {
			newTraceExporter = func(context.Context, string, map[string]string) (sdktrace.SpanExporter, error) {
				return &identityTraceExporter{err: errors.New("trace")}, nil
			}
			newMetricExporter = func(context.Context, string, map[string]string) (sdkmetric.Exporter, error) {
				e := &shutdownMetricExporter{identityMetricExporter: identityMetricExporter{err: errors.New("metric")}}
				if mode == "shutdown" {
					e.shutdownErr = shutdownErr
				}
				return e, nil
			}
			var traceCalls, metricCalls atomic.Int64
			c, err := NewWithOptions(context.Background(), "http://example.invalid/"+mode, WithLogger("empty"), WithExportErrorHandler(func(err error) {
				if err.Error() == "trace" {
					traceCalls.Add(1)
				} else {
					metricCalls.Add(1)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			_, s := c.Start(context.Background(), "final")
			s.End()
			c.Counter(context.Background(), "final", 1)
			ctx := context.Background()
			if mode == "expired" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			err = c.Shutdown(ctx)
			switch mode {
			case "final":
				if err != nil || traceCalls.Load() != 1 || metricCalls.Load() != 1 {
					t.Fatalf("final: %v trace=%d metric=%d", err, traceCalls.Load(), metricCalls.Load())
				}
			case "shutdown":
				if !errors.Is(err, shutdownErr) {
					t.Fatalf("shutdown error lost: %v", err)
				}
			case "expired":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("context error lost: %v", err)
				}
			}
		})
	}
	select {
	case err := <-global.errors:
		t.Fatalf("final export leaked: %v", err)
	default:
	}
}
