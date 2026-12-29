# MongoDB Wrapper
- https://www.mongodb.com
- https://github.com/mongodb/mongo-go-driver

## Usage
```
      import (
              "github.com/kelchy/go-lib/mongo"
      )
```
- Initialization - for simplicity this example shows getting from env. but developer can opt to use config manager
```
uri := os.Getenv("MONGOURI")
Mongo, e := mongo.New(uri)
```
- Insert doc in collection
```
        list := []interface{}{}
        inserted := Mongo.InsertMany(nil, 0, "cdr", list, false)
```
- Find doc in collection
```
        cdrs, e := Mongo.Find(nil, 0, "cdr", mongo.M{}, mongo.M{"sort": "start", "order": int64(-1), "skip": int64(0), "limit": int64(100)})
        if e != nil {
                res.Error = e.Error()
                router.JSON(w, r, res)
        }
```
- Read only some fields with "projection" (a bson.D, bson.M or map[string]interface{}) on Find, FindInto and FindOne, so fields a reader must never load (secrets, credentials, personal data) stay on the server. Absent or nil returns whole documents, as before. An option of the wrong type ("projection", "skip", "limit", "sort", "order", "sorts") is an error, not a panic. Upgrade note: a "sorts" value that is not a bson.D used to be ignored silently and is now an error, so a caller that relied on it being ignored will see a new error after upgrading
```
        docs, e := Mongo.Find(ctx, "users", bson.M{"_id": id}, map[string]interface{}{
                "projection": bson.D{{Key: "password_hash", Value: 0}}})
```
- Sort on several keys (ties broken in order), with "sorts" instead of "sort"/"order"
```
        docs, e := Mongo.Find(ctx, "lines", bson.M{"tenant_id": t}, map[string]interface{}{
                "sorts": bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}, "limit": int64(100)})
```
- Ensure an index (named, unique, partial, compound or TTL) without importing the driver
```
        _, e := Mongo.EnsureIndex(ctx, "deliveries", mongo.Index{
                Name:    "claim_due",
                Keys:    []mongo.Key{{Field: "state", Order: 1}, {Field: "due", Order: 1}},
                Partial: map[string]any{"state": "queued"},
        })
```
- Claim a doc atomically: update the first match and get it back (ErrNoDocuments when none match, not logged)
```
        res, e := Mongo.ClaimOne(ctx, "deliveries", map[string]any{"state": "queued"},
                map[string]any{"$set": map[string]any{"state": "sending"}},
                mongo.ClaimOptions{Sort: []mongo.Key{{Field: "due", Order: 1}}, ReturnAfter: true})
        if errors.Is(e, mongo.ErrNoDocuments) {
                // nothing to claim
        }
```
- Find a document by the hexadecimal ID returned from InsertOne
```
        insertedID, e := Mongo.InsertOne(ctx, "users", user)
        if e != nil {
                return e
        }
        id, e := mongo.ObjectIDFromHex(insertedID.(string))
        if e != nil {
                return e
        }
        result, e := Mongo.FindOne(ctx, "users", map[string]interface{}{"_id": id}, nil)
        if e != nil {
                return e
        }
        e = result.Decode(&user)
```
- Insert file in gridFS
```
        filesize, e := Mongo.FSset("/tmp/cdr.csv")
        if e != nil {
                log.Error(e)
        }
```
- Find file in gridFS
```
        files, e := Mongo.FSlist(mongo.M{"metadata.type": listType}, "uploadDate", -1, 0, 100)
        if e != nil {
                log.Error(e)
                router.JSON(w, r, res)
                return
        }
```

- Perform transaction for arbitrary number of operations and different types of operations
```
    actions := []map[string]interface{}{
        {
            "operation": "insertOne", // the type of operation. currently only updateOne, insertOne, insertMany, updateMany are supported
            "collection": "test", // collection name
            "doc": map[string]interface{}{
                "_id": 12345,
                "product": "PRD2",
                "price": 5,
            },
        },
        {
            "operation": "updateOne",
            "collection": "test",
			"filter": map[string]interface{}{
				"product": "PRD6",
			},
			"update" : map[string]interface{}{
				"$set": map[string]interface{}{
					"price": 100,
				},
			},
        },
    }
   response, err := mongoClient.Transaction(actions, 10)
```

All library error logs keep their scope names and include only a fixed operation,
collection name where applicable, and a numeric error code or fixed error kind.
Documents, filters, updates, server code names, raw error messages, hostnames,
file names and file paths are omitted. Nested transaction write logs remain
suppressed, and expected outcomes such as `ErrNoDocuments` keep their existing
logging policy.

Connect and ping logs distinguish `authentication_failed`, `connection_refused`
and `host_not_found` (typed DNS lookup failures indicating a missing host)
when the driver retains typed causes, including server-selection snapshots;
otherwise they use kinds such as `timeout` or `unknown`. Text-only causes cannot
be distinguished safely. File reads use `not_found` or `permission` when available.
Existing transaction classifications and command telemetry values are unchanged.

Upgrade note (v1.7.1): logs are less detailed. Returned errors are unchanged and
still contain the full detail; callers control how they handle that detail.

## Optional command telemetry

`NewWithOptions(ctx, uri, mongo.WithObserver(observer))` accepts a
`common.Observer` at construction. Like `NewContext`, it requires a database
name in the URI. `New` keeps its legacy behavior and does not require one.
Nil observers, including typed nil pointers, install no monitor and emit nothing.

```go
import (
    "context"

    "github.com/kelchy/go-lib/common"
    "github.com/kelchy/go-lib/mongo"
)

func connect(ctx context.Context, uri string, observer common.Observer) (mongo.Client, error) {
    return mongo.NewWithOptions(ctx, uri, mongo.WithObserver(observer))
}
```

Each monitored command (including the constructor's ping and each retry) starts
one client span `mongo.<command>` under the caller's context, with
`mongo.command` and `mongo.database`. It ends with `mongo.result`: `ok`, `write`,
`command`, `canceled`, `timeout` or `network`. Failures add `error.type`, a numeric
server code when available, otherwise a fixed error kind. Span status is set
when the observer supports it; no error events or raw errors are recorded.
Replies with `writeErrors` or `writeConcernError` count as failed writes even
when the driver reports the command as succeeded. Client-level `bulkWrite`
replies with a positive `nErrors` also count as failed writes: only the first
failed entry's numeric code in `cursor.firstBatch` is inspected. Other commands'
cursors are never inspected. The first write error's numeric code is used, with
`write` as a fallback for a missing or invalid code, or a bulk error outside the
first batch.
Reading these codes never modifies the reply or the caller's result or error.
Unacknowledged writes report successful transmission, not server acceptance.

The histogram `mongo.command.duration` records the driver's command duration in
seconds, labeled by `mongo.command`, `mongo.result`, and `error.type` on failure.
Database names are span-only to keep metric cardinality low. Server selection
and connection checkout failures before a command starts emit no command span;
streaming replies without a new command emit none either.

Command bodies, filters, replies, document values, collection names, connection
URIs, credentials and error messages (including `errmsg`, `keyValue` and
`keyPattern`) are never sent to the observer. The existing logger is unchanged.

## Callback transactions

`WithTransaction(ctx, fn)` uses snapshot read concern, majority write concern,
and primary reads (also when the client URI prefers secondaries). A replica set
or sharded cluster is required. The legacy `Transaction` API is unchanged.

```go
import (
    "context"
    "errors"
    "time"

    "github.com/kelchy/go-lib/mongo"
)

func reserve(parent context.Context, client mongo.Client, id string) error {
    ctx, cancel := context.WithTimeout(parent, 5*time.Second)
    defer cancel()
    return client.WithTransaction(ctx, func(ctx context.Context) error {
        // Re-read and re-check on every attempt.
        result, err := client.FindOne(ctx, "inventory", map[string]any{"_id": id}, nil)
        if err != nil { return err }
        var item struct { Available int `bson:"available"` }
        if err := result.Decode(&item); err != nil { return err }
        if item.Available < 1 { return errors.New("out of stock") }
        updated, err := client.UpdateOneResult(ctx, "inventory",
            map[string]any{"_id": id, "available": item.Available},
            map[string]any{"$inc": map[string]any{"available": -1}}, nil)
        if err != nil { return err }
        if updated.MatchedCount == 0 { return errors.New("inventory changed") }
        return nil
    })
}
```

The callback can run more than once: do not perform side effects outside the
database. Always use the context passed to the callback; the outer context runs
operations outside the transaction. Derived contexts, including `SetContext`,
preserve the session. `FSset` and `FSget` create their own background contexts
and do not participate. Do not swallow a database error inside the callback:
return it so the driver can abort or retry. Returned errors retain their types
and labels for `errors.Is`, `errors.As`, and driver retry decisions. Existing
methods retain their logging behavior.

With driver v2.4.2, the retry budget is about 120 seconds, even without a caller
deadline; it is checked after failures and is not a hard limit on one callback
run. A deadline limits database operations and stops further callback attempts.
Before each attempt this helper checks the context: cancellation or expiry then
returns `ctx.Err()` (matching `context.Canceled` or `context.DeadlineExceeded`),
which can replace the previous transient error. An already-cancelled context
never invokes the callback. A nil callback returns an error.

The driver ignores the caller's deadline and cancellation during commit and
abort, so these can finish after the deadline and a successful commit can still
return nil. A callback that ignores its context is not interrupted. The session
is always ended, including when the callback panics; the panic propagates.
