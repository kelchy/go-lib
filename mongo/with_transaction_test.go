package mongo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func assertTransactionSessionEnded(t *testing.T, session *mongo.Session) {
	t.Helper()
	if session == nil {
		t.Fatal("callback received no session")
	}
	if err := session.AdvanceOperationTime(nil); err == nil {
		t.Fatal("session still usable after WithTransaction")
	}
}

func TestWithTransactionValidation(t *testing.T) {
	if err := (Client{}).WithTransaction(context.Background(), nil); err == nil {
		t.Fatal("nil callback accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (Client{}).WithTransaction(ctx, func(context.Context) error { t.Fatal("called with canceled context"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context: %v", err)
	}
	want := errors.New("session creation failed")
	if err := withTransaction(context.Background(), func(context.Context) error { t.Fatal("called after session failure"); return nil }, func() (*mongo.Session, error) { return nil, want }); !errors.Is(err, want) {
		t.Fatalf("StartSession error: %v", err)
	}

}

func TestWithTransactionCallback(t *testing.T) {
	for _, outcome := range []string{"commit", "error", "panic", "cancel retry"} {
		t.Run(outcome, func(t *testing.T) {
			connection, _ := mockMongo(t, bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}}, bson.D{{Key: "ok", Value: 1}})
			client := Client{Connection: connection, Db: connection.Database("test")}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var session *mongo.Session
			want := &os.PathError{Op: "condition", Path: "item", Err: errors.New("callback error")}
			var got error
			calls := 0
			func() {
				defer func() {
					p := recover()
					if outcome == "panic" {
						if p != "callback panic" {
							t.Fatalf("panic = %v", p)
						}
					} else if p != nil {
						t.Fatalf("unexpected panic: %v", p)
					}
				}()
				got = client.WithTransaction(ctx, func(ctx context.Context) error {
					calls++
					session = mongo.SessionFromContext(ctx)
					if _, err := client.InsertOne(ctx, "items", bson.M{"_id": 1}); err != nil {
						return err
					}
					switch outcome {
					case "error":
						return fmt.Errorf("condition: %w", want)
					case "panic":
						panic("callback panic")
					case "cancel retry":
						cancel()
						return mongo.CommandError{Labels: []string{"TransientTransactionError"}}
					default:
						return nil
					}
				})
			}()
			if outcome == "error" {
				var command *os.PathError
				if !errors.Is(got, want) || !errors.As(got, &command) || command.Op != "condition" {
					t.Fatalf("error identity/type lost: %v", got)
				}
			} else if outcome == "cancel retry" {
				if !errors.Is(got, context.Canceled) {
					t.Fatalf("retry cancellation: %v", got)
				}
			} else if got != nil {
				t.Fatal(got)
			}
			if calls != 1 {
				t.Fatalf("callback called %d times", calls)
			}
			assertTransactionSessionEnded(t, session)
		})
	}
}

func TestWithTransactionRetries(t *testing.T) {
	transient := bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 112}, {Key: "errmsg", Value: "conflict"}, {Key: "errorLabels", Value: bson.A{"TransientTransactionError"}}}
	unknown := bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 91}, {Key: "errmsg", Value: "commit uncertain"}, {Key: "errorLabels", Value: bson.A{"UnknownTransactionCommitResult"}}}
	ok := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}}
	connection, _ := mockMongo(t, transient, ok, ok, unknown, ok)
	client := Client{Connection: connection, Db: connection.Database("test")}
	calls := 0
	if err := client.WithTransaction(context.Background(), func(ctx context.Context) error {
		calls++
		_, err := client.InsertOne(ctx, "items", bson.M{"_id": 1})
		return err
	}); err != nil || calls != 2 {
		t.Fatalf("retry result = %v, calls = %d", err, calls)
	}
}

func TestWithTransactionDeadline(t *testing.T) {
	connection, _ := mockMongo(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	calls := 0
	err := (Client{Connection: connection}).WithTransaction(ctx, func(context.Context) error {
		calls++
		<-ctx.Done()
		return mongo.CommandError{Labels: []string{"TransientTransactionError"}}
	})
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
