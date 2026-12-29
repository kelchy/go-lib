package mongo

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

// WithTransaction runs fn with snapshot reads, majority writes and primary reads.
// Use fn's context for every database operation. The driver may rerun fn; return
// database errors unchanged and avoid side effects outside the database.
func (client Client) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return withTransaction(ctx, fn, func() (*mongo.Session, error) {
		return client.Connection.StartSession()
	})
}

func withTransaction(ctx context.Context, fn func(context.Context) error, startSession func() (*mongo.Session, error)) error {
	if fn == nil {
		return errors.New("mongo: transaction callback must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	session, err := startSession()
	if err != nil {
		return err
	}
	defer session.EndSession(context.Background())

	_, err = session.WithTransaction(ctx, func(sessionCtx context.Context) (any, error) {
		// Stop before invoking user code again when a retry outlives ctx.
		if err := sessionCtx.Err(); err != nil {
			return nil, err
		}
		return nil, fn(sessionCtx)
	}, options.Transaction().
		SetReadConcern(readconcern.Snapshot()).
		SetWriteConcern(writeconcern.Majority()).
		SetReadPreference(readpref.Primary()))
	return err
}
