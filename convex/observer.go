package convex

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/kelchy/go-lib/common"
)

// WithObserver plugs in observability, like http/client's SetObserver:
// every Query, Mutation, Action and Function call (and their Into forms,
// which call through) gets a client span named convex.query,
// convex.mutation, convex.action or convex.function, plus a
// convex.call.duration histogram in seconds by kind and outcome, both
// through the observer. The otel module's singleton implements
// common.Observer. Nil (the default) emits nothing, and importing this
// package never pulls in OpenTelemetry.
//
// Span attributes are the function path (code, not data), the component
// path when set, server.address (host only) and convex.result: "ok", or
// the error kind (closed, invalid, transport, http, protocol, function
// or canceled), also recorded as error.type with the error on the span.
// A mutation span starts before the serialisation queue, so its duration
// includes the wait and a caller cancelled while queued is recorded as
// "canceled". Application errors thrown by a function count as failures
// with result "function", so dashboards can filter them out by that
// attribute.
// Args, results, the auth token or admin key and actingAs are never
// recorded. If the observer also implements
// Inject(context.Context, http.Header), trace context is propagated to
// the deployment; the otel singleton does.
func WithObserver(observer common.Observer) Option {
	return func(c *config) { c.observer = observer }
}

// SetObserver sets the observer for subsequent calls, replacing any
// WithObserver option. Nil disables observability. It affects every
// holder of this shared singleton, and the singleton cache key still
// names the observer passed at construction: a later NewWithOptions
// with that original observer returns this same client, now reporting
// to the observer set here.
func (client *Client) SetObserver(observer common.Observer) {
	client.mu.Lock()
	client.observer = observer
	client.mu.Unlock()
}

func (client *Client) observerOrNoop() common.Observer {
	client.mu.RLock()
	defer client.mu.RUnlock()
	if client.observer == nil {
		return common.NoopObserver{}
	}
	return client.observer
}

// observerKey identifies an observer for the singleton cache, so clients
// built with different observers are never silently shared.
func observerKey(observer common.Observer) string {
	if observer == nil {
		return ""
	}
	value := reflect.ValueOf(observer)
	switch value.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return fmt.Sprintf("%T:%x", observer, value.Pointer())
	default:
		return fmt.Sprintf("%T:%#v", observer, observer)
	}
}

// contextInjector is the optional observer capability for propagating
// trace context downstream. It is matched structurally so this package
// does not depend on the otel module.
type contextInjector interface {
	Inject(ctx context.Context, header http.Header)
}

// inject propagates trace context into the request headers when the
// observer supports it.
func (client *Client) inject(ctx context.Context, header http.Header) {
	if injector, ok := client.observerOrNoop().(contextInjector); ok {
		injector.Inject(ctx, header)
	}
}

// callKind is the low-cardinality call kind behind a log scope:
// CONVEX_QUERY becomes query.
func callKind(scope string) string {
	return strings.ToLower(strings.TrimPrefix(scope, "CONVEX_"))
}

// startCallSpan begins the client span for one function call. Only the
// function path, component path and deployment host are recorded.
func (client *Client) startCallSpan(ctx context.Context, kind, componentPath, path string) (context.Context, common.Span) {
	attrs := []common.Attr{
		common.StringAttr(common.SpanKindAttr, "client"),
		common.StringAttr("convex.kind", kind),
		common.StringAttr("convex.function.path", path),
	}
	if componentPath != "" {
		attrs = append(attrs, common.StringAttr("convex.component.path", componentPath))
	}
	if parsed, err := url.Parse(client.URI); err == nil {
		if host := parsed.Hostname(); host != "" {
			attrs = append(attrs, common.StringAttr("server.address", host))
		}
	}
	return client.observerOrNoop().Start(ctx, "convex."+kind, attrs...)
}

// finishCallSpan records the outcome and duration, then ends the span.
func (client *Client) finishCallSpan(ctx context.Context, span common.Span, kind, outcome string, started time.Time, callErr error) {
	span.SetAttributes(common.StringAttr("convex.result", outcome))
	if callErr != nil {
		span.SetAttributes(common.StringAttr("error.type", outcome))
		span.RecordError(callErr)
		common.SetSpanStatus(span, common.SpanStatusFailure)
	} else {
		common.SetSpanStatus(span, common.SpanStatusSuccess)
	}
	client.observerOrNoop().Histogram(ctx, "convex.call.duration", time.Since(started).Seconds(),
		common.StringAttr("convex.kind", kind),
		common.StringAttr("convex.result", outcome))
	span.End()
}
