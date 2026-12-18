package text

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/kelchy/go-lib/common"
)

// WithObserver plugs in observability for RESTChannel sends, like
// the harness's agent.WithObserver and the http client's
// SetObserver: every send gets a client span (named by method) and
// an http.client.request.duration histogram in seconds, both
// through the observer. The otel module's singleton implements
// common.Observer. Nil (the default) emits nothing and sends are
// unchanged, and importing this package never pulls in
// OpenTelemetry.
//
// Headers, query strings and bodies are never recorded, and
// neither is the URL path, which can carry identifiers. If the
// observer also implements Inject(context.Context, http.Header),
// trace context is propagated to the gateway; the otel singleton
// does. Pass the same observer here and in Config.Observer (or on
// the harness) so the send joins the turn's trace: Bridge writes
// each reply in the context of the session that produced it, so
// the client span parents to the session's invoke_agent span.
func WithObserver(observer common.Observer) RESTOption {
	return func(c *restChannel) { c.observer = observer }
}

func (c *restChannel) observerOrNoop() common.Observer {
	if c.observer == nil {
		return common.NoopObserver{}
	}
	return c.observer
}

// contextInjector is the optional observer capability for
// propagating trace context downstream. It is matched structurally
// so this package does not depend on the otel module.
type contextInjector interface {
	Inject(ctx context.Context, header http.Header)
}

// startSpan begins the client span for one send. Only the scheme
// and host of the target are recorded; an unparseable URL records
// neither.
func (c *restChannel) startSpan(ctx context.Context, target string) (context.Context, common.Span) {
	attrs := []common.Attr{
		common.StringAttr(common.SpanKindAttr, "client"),
		common.StringAttr("http.request.method", http.MethodPost),
	}
	if parsed, err := url.Parse(target); err == nil {
		if parsed.Scheme != "" {
			attrs = append(attrs, common.StringAttr("url.scheme", parsed.Scheme))
		}
		if host := parsed.Hostname(); host != "" {
			attrs = append(attrs, common.StringAttr("server.address", host))
		}
		if port := parsed.Port(); port != "" {
			if n, err := strconv.Atoi(port); err == nil {
				attrs = append(attrs, common.IntAttr("server.port", n))
			}
		}
	}
	return c.observerOrNoop().Start(ctx, http.MethodPost, attrs...)
}

// inject propagates trace context into the request headers when
// the observer supports it.
func (c *restChannel) inject(ctx context.Context, header http.Header) {
	if injector, ok := c.observerOrNoop().(contextInjector); ok {
		injector.Inject(ctx, header)
	}
}

// finishSpan records the outcome and duration, then ends the span.
// Client spans are marked failed for 4xx and above and for request
// or transport errors, per HTTP semantic conventions, mirroring
// the http client.
func (c *restChannel) finishSpan(ctx context.Context, span common.Span, status int, started time.Time, reqErr error) {
	attrs := []common.Attr{
		common.StringAttr("http.request.method", http.MethodPost),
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
	c.observerOrNoop().Histogram(ctx, "http.client.request.duration", time.Since(started).Seconds(), attrs...)
	span.End()
}
