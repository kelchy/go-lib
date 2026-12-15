package agent

import (
	"context"
	"errors"
	"strings"

	"github.com/kelchy/go-lib/common"
)

// RedactObserver wraps an observer for WithObserver or voice.Config.Observer.
// It omits conversation IDs, tool names and tool call IDs from agent spans
// and records a fixed error instead of the original. Metrics pass through.
// Content capture is independent. Leave it disabled to exclude message and
// tool content. This wrapper does not change logging, hooks or returned errors.
func RedactObserver(observer common.Observer) common.Observer {
	if observer == nil {
		return common.NoopObserver{}
	}
	return redactedObserver{observer}
}

type redactedObserver struct{ common.Observer }

func (o redactedObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	if strings.HasPrefix(name, "execute_tool ") {
		name = "execute_tool"
	}
	ctx, span := o.Observer.Start(ctx, name, redactedAttrs(attrs)...)
	return ctx, redactedSpan{span}
}

func redactedAttrs(attrs []common.Attr) []common.Attr {
	safe := make([]common.Attr, 0, len(attrs))
	for _, attr := range attrs {
		switch attr.Key {
		case "gen_ai.conversation.id", "gen_ai.tool.name", "gen_ai.tool.call.id":
			continue
		}
		safe = append(safe, attr)
	}
	return safe
}

type redactedSpan struct{ common.Span }

func (s redactedSpan) SetAttributes(attrs ...common.Attr) {
	s.Span.SetAttributes(redactedAttrs(attrs)...)
}

var errRedacted = errors.New("agent operation failed")

func (s redactedSpan) RecordError(err error) {
	if err != nil {
		s.Span.RecordError(errRedacted)
	}
}
