package server

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kelchy/go-lib/common"
)

// SetObserver plugs in observability, like the agent harness's
// WithObserver: every request gets a server span (named by method, with
// http.route once routing resolves) and an http.server.request.duration
// histogram in seconds, both through the observer. The otel module's
// singleton implements common.Observer. Nil (the default) emits nothing,
// and importing this package never pulls in OpenTelemetry.
//
// Headers, query strings and bodies are never recorded. Paths in the
// log skip list ("/" by default, for health checks) are not observed
// either. If the observer also implements
// Extract(context.Context, http.Header) context.Context, incoming trace
// context is continued only from a trusted source (see
// Options.TrustedTraceSources); the otel singleton implements Extract.
// By default only internal sources (loopback and private addresses,
// resolved through TrustedProxies when proxied) are trusted, so public
// clients cannot force sampling or choose the trace ID: their
// traceparent/tracestate/baggage are dropped and the request starts a
// new root span (unless the request context already holds a span).
func (rtr *Router) SetObserver(observer common.Observer) {
	rtr.observer = observer
}

func (rtr *Router) observerOrNoop() common.Observer {
	if rtr.observer == nil {
		return common.NoopObserver{}
	}
	return rtr.observer
}

// contextExtractor is the optional observer capability for continuing an
// incoming trace. It is matched structurally so this package does not
// depend on the otel module.
type contextExtractor interface {
	Extract(ctx context.Context, header http.Header) context.Context
}

func (rtr *Router) startSpan(r *http.Request) (context.Context, common.Span) {
	observer := rtr.observerOrNoop()
	ctx := r.Context()
	if extractor, ok := observer.(contextExtractor); ok && rtr.trustTraceSource(r) {
		ctx = extractor.Extract(ctx, r.Header)
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return observer.Start(ctx, spanName(r.Method),
		common.StringAttr(common.SpanKindAttr, "server"),
		common.StringAttr("http.request.method", spanName(r.Method)),
		common.StringAttr("url.scheme", scheme),
		common.StringAttr("server.address", r.Host),
		common.StringAttr("network.protocol.version", r.Proto),
	)
}

// spanName is the low-cardinality span name: the method, or _OTHER for
// non-standard methods, per HTTP semantic conventions.
func spanName(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodHead, http.MethodOptions,
		http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "_OTHER"
	}
}

// finishSpan records the outcome and duration, then ends the span. A
// status of 0 means the handler wrote nothing, which net/http serves as
// 200. Server spans are marked failed only for 5xx and panics.
func (rtr *Router) finishSpan(ctx context.Context, span common.Span, r *http.Request, status int, seconds float64, panicErr error) {
	if status == 0 {
		status = http.StatusOK
	}
	attrs := []common.Attr{
		common.StringAttr("http.request.method", spanName(r.Method)),
		common.IntAttr("http.response.status_code", status),
	}
	if route := routePattern(r); route != "" {
		attrs = append(attrs, common.StringAttr("http.route", route))
	}
	span.SetAttributes(attrs...)
	switch {
	case panicErr != nil:
		span.RecordError(panicErr)
		common.SetSpanStatus(span, common.SpanStatusFailure)
	case status >= http.StatusInternalServerError:
		span.SetAttributes(common.StringAttr("error.type", "500"))
		common.SetSpanStatus(span, common.SpanStatusFailure)
	default:
		common.SetSpanStatus(span, common.SpanStatusSuccess)
	}
	rtr.observerOrNoop().Histogram(ctx, "http.server.request.duration", seconds, attrs...)
	span.End()
}

// routePattern is the matched chi route template, empty when no route
// matched. The template, never the raw path, keeps cardinality bounded.
func routePattern(r *http.Request) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		return rctx.RoutePattern()
	}
	return ""
}
