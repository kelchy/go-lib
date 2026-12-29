package otel

import (
	"context"
	"net/http"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestTraceContext(t *testing.T) {
	traceID := trace.TraceID{0xab, 0xcd, 0xef, 1}
	spanID := trace.SpanID{0xab, 0xcd, 0xef, 2}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"nil", nil},
		{"no span", context.Background()},
		{"invalid", trace.ContextWithSpanContext(context.Background(), trace.SpanContext{})},
		{"missing trace", trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{SpanID: spanID, TraceFlags: trace.FlagsSampled}))},
		{"missing span", trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, TraceFlags: trace.FlagsSampled}))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tid, sid, sampled := TraceContext(tc.ctx); tid != "" || sid != "" || sampled {
				t.Fatalf("TraceContext = %q, %q, %v", tid, sid, sampled)
			}
		})
	}
	for _, flags := range []trace.TraceFlags{0, trace.FlagsSampled} {
		ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: traceID, SpanID: spanID, TraceFlags: flags,
		}))
		if tid, sid, sampled := TraceContext(ctx); tid != "abcdef01000000000000000000000000" || sid != "abcdef0200000000" || sampled != (flags == trace.FlagsSampled) {
			t.Fatalf("TraceContext = %q, %q, %v (flags %v)", tid, sid, sampled, flags)
		}
	}
}

func TestTraceContextExtractAndStart(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	client, err := NewWithOptions(context.Background(), "", WithPrometheus(), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()
	for _, flags := range []string{"00", "01"} {
		header := http.Header{}
		header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"+flags)
		ctx := client.Extract(context.Background(), header)
		tid, sid, sampled := TraceContext(ctx)
		if tid != "4bf92f3577b34da6a3ce929d0e0e4736" || sid != "00f067aa0ba902b7" || sampled != (flags == "01") {
			t.Fatalf("remote TraceContext = %q, %q, %v", tid, sid, sampled)
		}
		ctx, span := client.Start(ctx, "local")
		localTrace, localSpan, localSampled := TraceContext(ctx)
		span.End()
		if localTrace != tid || localSpan == "" || localSpan == sid || localSampled != sampled {
			t.Fatalf("local TraceContext = %q, %q, %v", localTrace, localSpan, localSampled)
		}
	}
}
