package mongo

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync"

	"github.com/kelchy/go-lib/common"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
)

// WithObserver emits a client span and duration histogram per monitored command.
// Nil, including a typed nil, disables telemetry. Only command/database names,
// outcomes and numeric error codes or fixed error kinds are reported, never
// command documents, replies, credentials or error messages.
func WithObserver(observer common.Observer) Option {
	return func(c *config) { c.observer = observer }
}

func observerOptions(opts ...Option) *options.ClientOptions {
	var c config
	for _, opt := range opts {
		if opt != nil {
			opt(&c)
		}
	}
	clientOptions := options.Client()
	if c.observer == nil {
		return clientOptions
	}
	value := reflect.ValueOf(c.observer)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			return clientOptions
		}
	}
	return clientOptions.SetMonitor(newCommandMonitor(c.observer).CommandMonitor)
}

// Request IDs wrap at int32. A connection executes one command at a time,
// so the pair remains unique among commands in flight.
type commandKey struct {
	connection string
	request    int64
}

type commandSpan struct {
	ctx     context.Context
	span    common.Span
	command string
}

type commandMonitor struct {
	*event.CommandMonitor
	mu      sync.Mutex
	pending map[commandKey]commandSpan
}

func newCommandMonitor(observer common.Observer) *commandMonitor {
	m := &commandMonitor{pending: make(map[commandKey]commandSpan)}
	finish := func(e event.CommandFinishedEvent, result, errorType string) {
		key := commandKey{e.ConnectionID, e.RequestID}
		m.mu.Lock()
		call, ok := m.pending[key]
		delete(m.pending, key)
		m.mu.Unlock()
		if !ok {
			return
		}
		attrs := []common.Attr{
			common.StringAttr("mongo.command", call.command),
			common.StringAttr("mongo.result", result),
		}
		status := common.SpanStatusSuccess
		if errorType != "" {
			attrs = append(attrs, common.StringAttr("error.type", errorType))
			status = common.SpanStatusFailure
		}
		call.span.SetAttributes(attrs...)
		common.SetSpanStatus(call.span, status)
		observer.Histogram(call.ctx, "mongo.command.duration", e.Duration.Seconds(), attrs...)
		call.span.End()
	}
	m.CommandMonitor = &event.CommandMonitor{
		Started: func(ctx context.Context, e *event.CommandStartedEvent) {
			ctx, span := observer.Start(ctx, "mongo."+e.CommandName,
				common.StringAttr(common.SpanKindAttr, "client"),
				common.StringAttr("mongo.command", e.CommandName),
				common.StringAttr("mongo.database", e.DatabaseName))
			m.mu.Lock()
			m.pending[commandKey{e.ConnectionID, e.RequestID}] = commandSpan{ctx, span, e.CommandName}
			m.mu.Unlock()
		},
		Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
			if code := writeErrorCode(e.CommandName, e.Reply); code != "" {
				finish(e.CommandFinishedEvent, "write", code)
				return
			}
			finish(e.CommandFinishedEvent, "ok", "")
		},
		Failed: func(_ context.Context, e *event.CommandFailedEvent) {
			kind := "command"
			errorType := kind
			var serverError driver.Error
			switch {
			case errors.Is(e.Failure, context.Canceled):
				kind, errorType = "canceled", "canceled"
			case mongo.IsTimeout(e.Failure):
				kind, errorType = "timeout", "timeout"
			case mongo.IsNetworkError(e.Failure):
				kind, errorType = "network", "network"
			case errors.As(e.Failure, &serverError):
				errorType = strconv.FormatInt(int64(serverError.Code), 10)
			}
			finish(e.CommandFinishedEvent, kind, errorType)
		},
	}
	return m
}

// Inspect only the numeric code, without decoding, retaining or mutating data.
// A malformed error entry still counts as a rejected write, with a fixed kind.
func writeErrorCode(command string, reply bson.Raw) string {
	// Only bulkWrite cursors contain write outcomes. Other commands can return
	// user documents with these same field names and must never be inspected.
	if command == "bulkWrite" {
		if count, ok := reply.Lookup("nErrors").AsInt64OK(); ok && count > 0 {
			batch, _ := reply.Lookup("cursor", "firstBatch").ArrayOK()
			entries, _ := batch.Values()
			for _, entry := range entries {
				if doc, ok := entry.DocumentOK(); ok {
					if result, ok := doc.Lookup("ok").AsInt64OK(); ok && result == 0 {
						return numericCode(entry)
					}
				}
			}
			return "write"
		}
	}
	if entries, ok := reply.Lookup("writeErrors").ArrayOK(); ok {
		if first, err := entries.IndexErr(0); err == nil {
			return numericCode(first)
		}
	}
	if concern, ok := reply.Lookup("writeConcernError").DocumentOK(); ok {
		return numericCode(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: concern})
	}
	return ""
}

func numericCode(value bson.RawValue) string {
	if doc, ok := value.DocumentOK(); ok {
		if code, ok := doc.Lookup("code").AsInt64OK(); ok {
			return strconv.FormatInt(code, 10)
		}
	}
	return "write"
}
