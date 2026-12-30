package mongo

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	drivermongo "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// D is an ordered document, re-exported so callers building compound keys,
// sorts or filters need not import the driver.
type D = bson.D

// E is one element of a D.
type E = bson.E

// ObjectID is a BSON ObjectID, re-exported for callers that use MongoDB IDs.
type ObjectID = bson.ObjectID

// NewObjectID returns a new BSON ObjectID.
func NewObjectID() ObjectID {
	return bson.NewObjectID()
}

// ObjectIDFromHex parses a hexadecimal BSON ObjectID.
func ObjectIDFromHex(s string) (ObjectID, error) {
	return bson.ObjectIDFromHex(s)
}

// Key is one ordered index or sort key. Order is 1 for ascending and -1 for
// descending.
type Key struct {
	Field string
	Order int
}

func (key Key) validate() error {
	if key.Field == "" {
		return fmt.Errorf("mongo: key field must not be empty")
	}
	if key.Order != 1 && key.Order != -1 {
		return fmt.Errorf("mongo: key %q order must be 1 or -1, got %d", key.Field, key.Order)
	}
	return nil
}

func keysDocument(keys []Key) (bson.D, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("mongo: at least one key is required")
	}
	doc := make(bson.D, len(keys))
	for i, key := range keys {
		if err := key.validate(); err != nil {
			return nil, err
		}
		doc[i] = bson.E{Key: key.Field, Value: key.Order}
	}
	return doc, nil
}

// Index describes an index without driver types. Keys keep their order, so
// a compound index needs no ordered document from the caller. Partial is a
// partial filter expression; ExpireAfter makes a TTL index when positive.
type Index struct {
	Name        string
	Keys        []Key
	Unique      bool
	Partial     map[string]any
	ExpireAfter time.Duration
}

// EnsureIndex creates the index described by index on a collection and
// returns its name. Creating an index that already exists with the same
// specification is a no-op in MongoDB, so callers can ensure their indexes
// on every start.
func (client Client) EnsureIndex(ctx context.Context, collection string, index Index) (string, error) {
	keys, err := keysDocument(index.Keys)
	if err != nil {
		return "", err
	}
	if index.ExpireAfter < 0 {
		return "", fmt.Errorf("mongo: index expireAfter must not be negative, got %s", index.ExpireAfter)
	}
	opts := options.Index()
	if index.Name != "" {
		opts.SetName(index.Name)
	}
	if index.Unique {
		opts.SetUnique(true)
	}
	if len(index.Partial) > 0 {
		opts.SetPartialFilterExpression(index.Partial)
	}
	if index.ExpireAfter > 0 {
		opts.SetExpireAfterSeconds(int32(index.ExpireAfter / time.Second))
	}
	name, err := client.Db.Collection(collection).Indexes().CreateOne(ctx, drivermongo.IndexModel{
		Keys:    keys,
		Options: opts,
	})
	if err != nil {
		client.log.Error("MONGO_ENSURE_INDEX", safeLogError("ensureIndex", collection, err))
	}
	return name, err
}

// ClaimOptions describes an atomic claim without driver types: Sort picks
// which matching document is claimed first (for example the most overdue),
// ReturnAfter returns the updated document instead of the original, and
// Upsert inserts when nothing matches.
type ClaimOptions struct {
	Sort        []Key
	ReturnAfter bool
	Upsert      bool
}

// ClaimOne updates the first document matching filter and returns it, in one
// atomic step, so callers can claim work without a race and without importing
// the driver to build options. A miss is returned as ErrNoDocuments but not
// logged.
func (client Client) ClaimOne(ctx context.Context, collection string, filter, update any,
	claim ClaimOptions) (*SingleResult, error) {
	opts := options.FindOneAndUpdate()
	if len(claim.Sort) > 0 {
		sort, err := keysDocument(claim.Sort)
		if err != nil {
			return nil, err
		}
		opts.SetSort(sort)
	}
	if claim.ReturnAfter {
		opts.SetReturnDocument(options.After)
	} else {
		opts.SetReturnDocument(options.Before)
	}
	opts.SetUpsert(claim.Upsert)
	return client.FindOneAndUpdate(ctx, collection, filter, update, opts)
}
