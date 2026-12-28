package otel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kelchy/go-lib/common"
	"go.opentelemetry.io/otel/trace"
)

func TestExtractAndSetStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := NewWithOptions(context.Background(), server.URL, WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()

	header := http.Header{}
	header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	ctx := client.Extract(nil, header) //nolint:staticcheck // nil ctx is part of the API contract
	sc := trace.SpanContextFromContext(ctx)
	if sc.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" || !sc.IsRemote() {
		t.Fatalf("extracted span context %+v", sc)
	}
	ctx, span := client.Start(ctx, "GET", common.StringAttr(common.SpanKindAttr, "server"))
	if got := trace.SpanContextFromContext(ctx).TraceID(); got != sc.TraceID() {
		t.Fatalf("child trace %s, want %s", got, sc.TraceID())
	}
	status, ok := span.(common.StatusSpan)
	if !ok {
		t.Fatal("span must implement common.StatusSpan")
	}
	status.SetStatus(common.SpanStatusSuccess)
	status.SetStatus(common.SpanStatusFailure)
	status.SetStatus(common.SpanStatusUnset)
	span.End()

	out := http.Header{}
	client.Inject(ctx, out)
	if got := out.Get("traceparent"); got == "" {
		t.Fatal("Inject set no traceparent")
	} else if roundTrip := client.Extract(nil, out); trace.SpanContextFromContext(roundTrip).TraceID() != sc.TraceID() { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatalf("injected traceparent %q does not round-trip", got)
	}
	empty := http.Header{}
	client.Inject(nil, empty) //nolint:staticcheck // nil ctx is part of the API contract
	if got := empty.Get("traceparent"); got != "" {
		t.Fatalf("nil ctx injected %q", got)
	}
}
