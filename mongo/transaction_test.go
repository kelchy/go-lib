package mongo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/log"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func transactionAction(operation string) map[string]interface{} {
	return map[string]interface{}{
		"operation": operation, "collection": "items",
		"doc":    bson.M{"_id": "document-marker"},
		"docs":   []interface{}{bson.M{"_id": "document-marker"}},
		"filter": bson.M{"_id": "filter-marker"},
		"update": bson.M{"$set": bson.M{"value": "update-marker"}},
	}
}

func transactionWrite(c Client, action map[string]interface{}) error {
	ctx := context.Background()
	switch action["operation"] {
	case "updateOne":
		_, err := c.UpdateOne(ctx, "items", action["filter"], action["update"], nil)
		return err
	case "updateMany":
		_, err := c.UpdateMany(ctx, "items", action["filter"], action["update"])
		return err
	case "insertOne":
		_, err := c.InsertOne(ctx, "items", action["doc"])
		return err
	default:
		_, _, err := c.InsertMany(ctx, "items", action["docs"].([]interface{}), false)
		return err
	}
}

func TestTransactionFailureLogs(t *testing.T) {
	for _, operation := range Operations {
		for _, failure := range []struct {
			name  string
			code  int
			field string
		}{
			{"duplicate", 11000, "writeErrors"},
			{"validation", 121, "writeErrors"},
			{"command", 123, ""},
			{"concern", 100, "writeConcernError"},
		} {
			t.Run(operation+"/"+failure.name, func(t *testing.T) {
				detail := bson.D{
					{Key: "code", Value: failure.code}, {Key: "errmsg", Value: "errmsg-marker"},
					{Key: "keyValue", Value: bson.M{"key": "key-value-marker"}},
					{Key: "keyPattern", Value: bson.M{"key-pattern-marker": 1}},
				}
				reply := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 0}}
				switch failure.field {
				case "writeErrors":
					detail = append(detail, bson.E{Key: "index", Value: 0})
					reply = append(reply, bson.E{Key: failure.field, Value: bson.A{detail}})
				case "writeConcernError":
					reply = append(reply, bson.E{Key: failure.field, Value: detail})
				default:
					reply = append(bson.D{{Key: "ok", Value: 0}}, detail...)
				}
				logger, _ := log.New("standard")
				action := transactionAction(operation)
				direct, _ := mockMongo(t, reply)
				baseline := Client{Connection: direct, Db: direct.Database("test"), log: logger}
				var want error
				directLog := logOutput(t, func() { want = transactionWrite(baseline, action) })
				// Direct writes retain their duplicate policy and use safe diagnostics.
				wantDirectLog := failure.code != 11000 || operation == "insertMany" || operation == "updateMany"
				if strings.Contains(directLog, "operation="+operation) != wantDirectLog || strings.Contains(directLog, "errmsg-marker") {
					t.Fatalf("direct write logging changed: %s", directLog)
				}
				connection, deployment := mockMongo(t, reply, bson.D{{Key: "ok", Value: 1}})
				c := Client{Connection: connection, Db: connection.Database("test"), log: logger}
				var got error
				var result interface{}
				logged := logOutput(t, func() { result, got = c.Transaction([]map[string]interface{}{action}, 10) })
				if got == nil || want == nil || reflect.TypeOf(got) != reflect.TypeOf(want) || got.Error() != want.Error() {
					t.Fatalf("returned error = %T %v, want %T %v", got, got, want, want)
				}
				var gotWrite, wantWrite mongo.WriteException
				var gotBulk, wantBulk mongo.BulkWriteException
				var gotCommand, wantCommand mongo.CommandError
				if errors.As(got, &gotWrite) != errors.As(want, &wantWrite) ||
					errors.As(got, &gotBulk) != errors.As(want, &wantBulk) ||
					errors.As(got, &gotCommand) != errors.As(want, &wantCommand) {
					t.Fatal("errors.As behavior changed")
				}
				if len(result.([]interface{})) != 0 {
					t.Fatalf("failed transaction result = %v", result)
				}
				// Check both output streams, including nested write logs and stacks.
				for _, marker := range []string{"document-marker", "filter-marker", "update-marker", "errmsg-marker", "key-value-marker", "key-pattern-marker"} {
					if strings.Contains(logged, marker) {
						t.Errorf("stderr leaked %s: %s", marker, logged)
					}
				}
				for _, safe := range []string{"MONGO_TRANSACTION_" + strings.ToUpper(operation), "operation=" + operation, "collection=items", "error=" + strconv.Itoa(failure.code)} {
					if !strings.Contains(logged, safe) {
						t.Errorf("stderr missing %q: %s", safe, logged)
					}
				}
				if strings.Contains(logged, "\"scope\":\"MONGO_"+strings.ToUpper(operation)+"\"") {
					t.Errorf("nested write logged: %s", logged)
				}
				deployment.AddResponses(reply)
				afterLog := logOutput(t, func() { _ = transactionWrite(c, action) })
				if strings.Contains(afterLog, "operation="+operation) != wantDirectLog || strings.Contains(afterLog, "errmsg-marker") {
					t.Fatalf("transaction changed original client's logger: %s", afterLog)
				}
			})
		}
	}
}

func TestTransactionTimeoutLog(t *testing.T) {
	connection, _ := mockMongo(t)
	logger, _ := log.New("standard")
	c := Client{Connection: connection, Db: connection.Database("test"), log: logger}
	var err error
	logged := logOutput(t, func() { _, err = c.Transaction([]map[string]interface{}{transactionAction("insertOne")}, 0) })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(logged, "error=timeout") || strings.Contains(logged, "document-marker") {
		t.Fatalf("Transaction timeout = %v, stderr: %s", err, logged)
	}
}

func TestTransactionErrorType(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"canceled", context.Canceled, "canceled"},
		{"timeout", context.DeadlineExceeded, "timeout"},
		{"network", mongo.CommandError{Message: "errmsg-marker", Labels: []string{"NetworkError"}}, "network"},
		{"command", mongo.CommandError{Code: 123, Name: "name-marker", Message: "errmsg-marker"}, "123"},
		{"write", mongo.WriteException{WriteErrors: mongo.WriteErrors{{Code: 121, Message: "errmsg-marker"}}}, "121"},
		{"write concern", mongo.WriteException{WriteConcernError: &mongo.WriteConcernError{Code: 100, Message: "errmsg-marker"}}, "100"},
		{"empty write", mongo.WriteException{}, "write"},
		{"bulk", mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{WriteError: mongo.WriteError{Code: 11000, Message: "errmsg-marker"}}}}, "11000"},
		{"bulk concern", mongo.BulkWriteException{WriteConcernError: &mongo.WriteConcernError{Code: 100, Message: "errmsg-marker"}}, "100"},
		{"empty bulk", mongo.BulkWriteException{}, "write"},
		{"unknown", errors.New("errmsg-marker"), "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Wrapped errors must retain the same safe classification.
			for _, err := range []error{tt.err, fmt.Errorf("wrapper-marker: %w", tt.err)} {
				if got := errorType(err, false); got != tt.want {
					t.Fatalf("transactionErrorType() = %q, want %q", got, tt.want)
				}
			}
		})
	}
}

func TestTransactionResultsAndAbort(t *testing.T) {
	for _, failure := range append([]string{""}, Operations...) {
		t.Run("failure="+failure, func(t *testing.T) {
			var commands []string
			clientOptions := options.Client().SetMonitor(&event.CommandMonitor{
				Started: func(_ context.Context, e *event.CommandStartedEvent) {
					commands = append(commands, e.CommandName)
				},
			})
			success := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}}
			var actions []map[string]interface{}
			var replies []bson.D
			wantResults := []interface{}{}
			var wantCommands []string
			for _, operation := range Operations {
				actions = append(actions, transactionAction(operation))
				command := "insert"
				result := map[string]interface{}{"operation": operation}
				switch operation {
				case "updateOne", "updateMany":
					command = "update"
					result["updatedCount"] = int64(1)
				case "insertOne":
					result["insertedId"] = "document-marker"
				case "insertMany":
					result["insertedCount"] = 1
					result["insertIds"] = []interface{}{"document-marker"}
				}
				wantCommands = append(wantCommands, command)
				if operation == failure {
					replies = append(replies, duplicateKey, success)
					wantCommands = append(wantCommands, "abortTransaction")
					break
				}
				replies = append(replies, success)
				wantResults = append(wantResults, result)
			}
			if failure == "" {
				// WithTransaction must still retry an uncertain commit using the driver.
				replies = append(replies, bson.D{
					{Key: "ok", Value: 0}, {Key: "code", Value: 123}, {Key: "errmsg", Value: "commit-marker"},
					{Key: "errorLabels", Value: bson.A{"UnknownTransactionCommitResult"}},
				}, success)
				wantCommands = append(wantCommands, "commitTransaction", "commitTransaction")
			}
			mockDeployment(clientOptions, replies...)
			connection, err := mongo.Connect(clientOptions)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = connection.Disconnect(context.Background()) })
			logger, _ := log.New("standard")
			c := Client{Connection: connection, Db: connection.Database("test"), log: logger}
			var result interface{}
			logged := logOutput(t, func() { result, err = c.Transaction(actions, 10) })
			if (failure == "" && err != nil) || (failure != "" && !IsDuplicateKeyError(err)) {
				t.Fatalf("Transaction() error = %v", err)
			}
			if !reflect.DeepEqual(result, wantResults) {
				t.Fatalf("Transaction() result = %#v, want %#v", result, wantResults)
			}
			if !reflect.DeepEqual(commands, wantCommands) {
				t.Fatalf("commands = %v, want %v", commands, wantCommands)
			}
			if failure == "" && logged != "" {
				t.Fatalf("successful transaction logged: %s", logged)
			}
		})
	}
}
