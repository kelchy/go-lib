package common

import (
	"context"
	"errors"
	"testing"
)

func TestAttrHelpers(t *testing.T) {
	if a := StringAttr("k", "v"); a.Key != "k" || a.Value != "v" {
		t.Fatalf("StringAttr = %+v", a)
	}
	if a := IntAttr("k", 3); a.Key != "k" || a.Value != 3 {
		t.Fatalf("IntAttr = %+v", a)
	}
	if a := BoolAttr("k", true); a.Key != "k" || a.Value != true {
		t.Fatalf("BoolAttr = %+v", a)
	}
	if a := FloatAttr("k", 1.5); a.Key != "k" || a.Value != 1.5 {
		t.Fatalf("FloatAttr = %+v", a)
	}
	if SpanKindAttr == "" {
		t.Fatal("SpanKindAttr must be set")
	}
}

func TestNoopObserver(t *testing.T) {
	var obs Observer = NoopObserver{}
	ctx, span := obs.Start(nil, "op", StringAttr("k", "v")) //nolint:staticcheck // nil ctx is part of the API contract
	if ctx == nil {
		t.Fatal("Start must return a context")
	}
	span.SetAttributes(IntAttr("n", 1))
	span.RecordError(errors.New("boom"))
	span.End()
	obs.Histogram(ctx, "metric", 1, BoolAttr("ok", true))

	ctx2, _ := obs.Start(context.Background(), "op")
	if ctx2 == nil {
		t.Fatal("Start must return a context")
	}
}
