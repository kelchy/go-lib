package convex

import (
	"context"
	"time"
)

// MutationOptions controls Mutation execution.
type MutationOptions struct {
	// SkipQueue runs the mutation immediately instead of serialising it
	// behind other mutations on this client, matching the JS HTTP client.
	SkipQueue bool
}

// Mutation executes a mutation function. Mutations are serialised on the
// client by default; pass MutationOptions{SkipQueue: true} to run in
// parallel. ctx can be nil.
func (client *Client) Mutation(ctx context.Context, path string, args Args, opts ...MutationOptions) (interface{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	skipQueue := len(opts) > 0 && opts[0].SkipQueue
	// The span starts before the queue wait, so its duration is the
	// latency the caller sees and a caller cancelled while queued is
	// recorded (result "canceled") instead of leaving no trace.
	ctx, span := client.startCallSpan(ctx, "mutation", "", path)
	started := time.Now()
	if !skipQueue {
		select {
		case client.mutationSem <- struct{}{}:
		case <-ctx.Done():
			err := ctx.Err()
			client.log.Error("CONVEX_MUTATION", err)
			client.finishCallSpan(ctx, span, "mutation", "canceled", started, err)
			return nil, err
		}
		defer func() { <-client.mutationSem }()
	}
	return client.callSpan(ctx, span, "mutation", started, "CONVEX_MUTATION", "/api/mutation", "", path, args, true)
}

// MutationInto executes a mutation function and decodes the result into out.
// ctx can be nil.
func (client *Client) MutationInto(ctx context.Context, path string, args Args, out interface{}, opts ...MutationOptions) error {
	value, err := client.Mutation(ctx, path, args, opts...)
	if err != nil {
		return err
	}
	if err := decodeInto(value, out); err != nil {
		client.log.Error("CONVEX_MUTATION", err)
		return err
	}
	return nil
}

// Action executes an action function. Actions are not serialised. ctx can
// be nil.
func (client *Client) Action(ctx context.Context, path string, args Args) (interface{}, error) {
	return client.call(ctx, "CONVEX_ACTION", "/api/action", "", path, args, true)
}

// ActionInto executes an action function and decodes the result into out.
// ctx can be nil.
func (client *Client) ActionInto(ctx context.Context, path string, args Args, out interface{}) error {
	value, err := client.Action(ctx, path, args)
	if err != nil {
		return err
	}
	if err := decodeInto(value, out); err != nil {
		client.log.Error("CONVEX_ACTION", err)
		return err
	}
	return nil
}

// Function executes a function of unknown type, optionally inside a
// component (componentPath may be empty). ctx can be nil.
func (client *Client) Function(ctx context.Context, componentPath, path string, args Args) (interface{}, error) {
	return client.call(ctx, "CONVEX_FUNCTION", "/api/function", componentPath, path, args, false)
}

// FunctionInto executes a function of unknown type and decodes the result
// into out. ctx can be nil.
func (client *Client) FunctionInto(ctx context.Context, componentPath, path string, args Args, out interface{}) error {
	value, err := client.Function(ctx, componentPath, path, args)
	if err != nil {
		return err
	}
	if err := decodeInto(value, out); err != nil {
		client.log.Error("CONVEX_FUNCTION", err)
		return err
	}
	return nil
}
