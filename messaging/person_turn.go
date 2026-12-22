package messaging

import (
	"context"
	"time"
)

type PersonTurn struct {
	Sender string
	At     time.Time
}
type personTurnKey struct{}

func WithPersonTurn(ctx context.Context, sender string, at time.Time) context.Context {
	return context.WithValue(ctx, personTurnKey{}, PersonTurn{sender, at})
}

func PersonTurnFrom(ctx context.Context) (PersonTurn, bool) {
	t, ok := ctx.Value(personTurnKey{}).(PersonTurn)
	return t, ok
}

// WithoutPersonTurn removes the inbound turn and its reply authorization.
// Other values, cancellation and the deadline are kept.
func WithoutPersonTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, personTurnKey{}, nil)
}
