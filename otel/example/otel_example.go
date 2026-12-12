package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"

	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/otel"
)

func main() {
	// Stand-in collector. Real projects point at Grafana Cloud or another
	// OTLP/HTTP endpoint with an Authorization header.
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Println("collector received", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	obs, err := otel.NewWithOptions(context.Background(), collector.URL,
		otel.WithServiceName("example"),
	)
	if err != nil {
		log.Fatal(err)
	}

	ctx, span := obs.Start(context.Background(), "chat example-model",
		common.StringAttr(common.SpanKindAttr, "client"),
		common.StringAttr("gen_ai.operation.name", "chat"),
	)
	span.SetAttributes(common.IntAttr("gen_ai.usage.input_tokens", 128))
	span.End()
	obs.Histogram(ctx, "gen_ai.client.token.usage", 128,
		common.StringAttr("gen_ai.token.type", "input"))

	if err := obs.Shutdown(context.Background()); err != nil {
		log.Fatal(err)
	}
}
