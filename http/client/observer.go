package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/kelchy/go-lib/common"
)

// SetObserver plugs in observability, like the agent harness's
// WithObserver and the http server's SetObserver: every request gets a
// client span (named by method) and an http.client.request.duration
// histogram in seconds, both through the observer. The otel module's
// singleton implements common.Observer. Nil (the default) emits nothing,
// and importing this package never pulls in OpenTelemetry.
//
// Headers, query strings and bodies are never recorded, and neither is
// the URL path, which can carry identifiers. If the observer also
// implements Inject(context.Context, http.Header), trace context is
// propagated to the downstream server; the otel singleton does.
func (c *Client) SetObserver(observer common.Observer) {
	c.observer = observer
}

func (c Client) observerOrNoop() common.Observer {
	if c.observer == nil {
		return common.NoopObserver{}
	}
	return c.observer
}

// contextInjector is the optional observer capability for propagating
// trace context downstream. It is matched structurally so this package
// does not depend on the otel module.
type contextInjector interface {
	Inject(ctx context.Context, header http.Header)
}

// startSpan begins the client span for one request. Only the scheme and
// host of the target are recorded; an unparseable URL records neither.
// The server attributes are also returned so finishSpan can carry them
// onto the duration histogram, splitting it by downstream host.
func (c Client) startSpan(ctx context.Context, method, target string) (context.Context, common.Span, []common.Attr) {
	attrs := []common.Attr{
		common.StringAttr(common.SpanKindAttr, "client"),
		common.StringAttr("http.request.method", spanName(method)),
	}
	var serverAttrs []common.Attr
	if parsed, err := url.Parse(target); err == nil {
		if parsed.Scheme != "" {
			attrs = append(attrs, common.StringAttr("url.scheme", parsed.Scheme))
		}
		if host := parsed.Hostname(); host != "" {
			serverAttrs = append(serverAttrs, common.StringAttr("server.address", host))
		}
		if port := parsed.Port(); port != "" {
			if n, err := strconv.Atoi(port); err == nil {
				serverAttrs = append(serverAttrs, common.IntAttr("server.port", n))
			}
		}
	}
	attrs = append(attrs, serverAttrs...)
	ctx, span := c.observerOrNoop().Start(ctx, spanName(method), attrs...)
	return ctx, span, serverAttrs
}

// inject propagates trace context into the request headers when the
// observer supports it.
func (c Client) inject(ctx context.Context, header http.Header) {
	if injector, ok := c.observerOrNoop().(contextInjector); ok {
		injector.Inject(ctx, header)
	}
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

// finishSpan records the outcome and duration, then ends the span.
// Client spans are marked failed for 4xx and above and for request or
// transport errors, per HTTP semantic conventions.
func (c Client) finishSpan(ctx context.Context, span common.Span, method string, status int, started time.Time, reqErr error, serverAttrs []common.Attr) {
	attrs := []common.Attr{
		common.StringAttr("http.request.method", spanName(method)),
	}
	if status != 0 {
		attrs = append(attrs, common.IntAttr("http.response.status_code", status))
	}
	span.SetAttributes(attrs...)
	switch {
	case reqErr != nil:
		span.SetAttributes(common.StringAttr("error.type", "transport"))
		span.RecordError(reqErr)
		common.SetSpanStatus(span, common.SpanStatusFailure)
	case status >= http.StatusBadRequest:
		span.SetAttributes(common.StringAttr("error.type", strconv.Itoa(status)))
		common.SetSpanStatus(span, common.SpanStatusFailure)
	default:
		common.SetSpanStatus(span, common.SpanStatusSuccess)
	}
	c.observerOrNoop().Histogram(ctx, "http.client.request.duration", time.Since(started).Seconds(), append(attrs, serverAttrs...)...)
	span.End()
}
