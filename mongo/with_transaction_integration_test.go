package mongo

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

func TestWithTransactionLocalReplicaSet(t *testing.T) {
	uri := os.Getenv("MONGO_TRANSACTION_TEST_URI")
	if uri == "" {
		t.Skip("requires an explicitly provisioned disposable local replica set")
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Hostname() != "127.0.0.1" || !strings.HasPrefix(parsed.Path, "/transaction_test_299_") {
		t.Fatal("fixture must use 127.0.0.1 and a unique /transaction_test_299_ database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var commands []bson.Raw
	connection, err := driver.Connect(options.Client().ApplyURI(uri).SetMonitor(&event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		mu.Lock()
		defer mu.Unlock()
		commands = append(commands, append(bson.Raw(nil), e.Command...))
	}}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Disconnect(context.Background()) }()
	if err := connection.Ping(ctx, readpref.Primary()); err != nil {
		t.Fatal(err)
	}
	c := Client{Connection: connection, Db: connection.Database(strings.TrimPrefix(parsed.Path, "/"))}
	defer func() { _ = c.Db.Drop(context.Background()) }()
	info := c.Db.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}})
	var build struct{ Version string }
	if err := info.Decode(&build); err != nil {
		t.Fatal(err)
	}
	t.Log("server", build.Version)
	// Seed the collection before starting transactions.
	if _, err := c.InsertOne(ctx, "items", bson.M{"_id": "condition", "value": 0}); err != nil {
		t.Fatal(err)
	}
	t.Run("commit concerns isolation secondary preference", func(t *testing.T) {
		var session *driver.Session
		err := c.WithTransaction(ctx, func(tx context.Context) error {
			session = driver.SessionFromContext(tx)
			if _, err := c.InsertOne(tx, "items", bson.M{"_id": "committed"}); err != nil {
				return err
			}
			derived, done := SetContext(tx, time.Second)
			defer done()
			if _, err := c.FindOne(derived, "items", bson.M{"_id": "committed"}, nil); err != nil {
				return err
			}
			if _, err := c.FindOne(ctx, "items", bson.M{"_id": "committed"}, nil); !errors.Is(err, ErrNoDocuments) {
				return fmt.Errorf("outside saw uncommitted data: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		assertTransactionSessionEnded(t, session)
		if _, err := c.FindOne(ctx, "items", bson.M{"_id": "committed"}, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		snapshot, majority := false, false
		for _, cmd := range commands {
			if v, err := cmd.LookupErr("readConcern", "level"); err == nil && v.StringValue() == "snapshot" {
				snapshot = true
			}
			if _, err := cmd.LookupErr("commitTransaction"); err == nil {
				v, err := cmd.LookupErr("writeConcern", "w")
				majority = err == nil && v.StringValue() == "majority"
			}
		}
		if !snapshot || !majority {
			t.Fatalf("wire concerns: snapshot=%v majority=%v", snapshot, majority)
		}
	})
	t.Run("abort", func(t *testing.T) {
		want := errors.New("condition failed")
		var session *driver.Session
		err := c.WithTransaction(ctx, func(tx context.Context) error {
			session = driver.SessionFromContext(tx)
			if _, err := c.InsertOne(tx, "items", bson.M{"_id": "aborted"}); err != nil {
				return err
			}
			return fmt.Errorf("abort: %w", want)
		})
		if !errors.Is(err, want) {
			t.Fatal(err)
		}
		assertTransactionSessionEnded(t, session)
		if _, err := c.FindOne(ctx, "items", bson.M{"_id": "aborted"}, nil); !errors.Is(err, ErrNoDocuments) {
			t.Fatalf("aborted write visible: %v", err)
		}
	})
	t.Run("real write conflict rechecks state", func(t *testing.T) {
		calls := 0
		err := c.WithTransaction(ctx, func(tx context.Context) error {
			calls++
			result, err := c.FindOne(tx, "items", bson.M{"_id": "condition"}, nil)
			if err != nil {
				return err
			}
			var doc struct{ Value int }
			if err := result.Decode(&doc); err != nil {
				return err
			}
			if calls == 1 {
				if doc.Value != 0 {
					return errors.New("unexpected initial value")
				}
				if _, err := c.UpdateOne(ctx, "items", bson.M{"_id": "condition"}, bson.M{"$set": bson.M{"value": 1}}, nil); err != nil {
					return err
				}
			} else if doc.Value != 1 {
				return fmt.Errorf("retry read stale state: %d", doc.Value)
			}
			_, err = c.UpdateOne(tx, "items", bson.M{"_id": "condition"}, bson.M{"$set": bson.M{"value": 2}}, nil)
			return err
		})
		if err != nil || calls != 2 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
	t.Run("deadline stops retry and abort ignores expiry", func(t *testing.T) {
		short, done := context.WithTimeout(ctx, 100*time.Millisecond)
		defer done()
		calls := 0
		var session *driver.Session
		err := c.WithTransaction(short, func(tx context.Context) error {
			calls++
			session = driver.SessionFromContext(tx)
			if _, err := c.InsertOne(tx, "items", bson.M{"_id": "deadline"}); err != nil {
				return err
			}
			if _, err := c.UpdateOne(ctx, "items", bson.M{"_id": "condition"}, bson.M{"$inc": bson.M{"value": 1}}, nil); err != nil {
				return err
			}
			// Establish a real server conflict before the deadline expires.
			_, err := c.UpdateOne(tx, "items", bson.M{"_id": "condition"}, bson.M{"$inc": bson.M{"value": 1}}, nil)
			if err == nil {
				t.Fatal("expected snapshot write conflict")
			}
			<-short.Done()
			return err
		})
		if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
		assertTransactionSessionEnded(t, session)
		if _, err := c.FindOne(ctx, "items", bson.M{"_id": "deadline"}, nil); !errors.Is(err, ErrNoDocuments) {
			t.Fatalf("expired write visible: %v", err)
		}
	})
}
