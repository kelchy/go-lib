package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/kelchy/go-lib/log"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/auth"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/description"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
)

const privateDetail = "secret-marker host-marker.invalid filter-marker file-marker.txt /private/path-marker"

// Capture both streams, including logger stack traces. Drain concurrently so
// even a long stack cannot fill the pipe and stall a test.
func logOutput(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = stdout, stderr; _ = r.Close() }()
	done := make(chan string, 1)
	go func() { data, _ := io.ReadAll(r); done <- string(data) }()
	fn()
	_ = w.Close()
	return <-done
}

func assertSafeLog(t *testing.T, output, scope, operation, collection, kind string) {
	t.Helper()
	for _, secret := range strings.Fields(privateDetail) {
		if strings.Contains(output, secret) {
			t.Errorf("output leaked %q: %s", secret, output)
		}
	}
	for _, safe := range []string{scope, "operation=" + operation, "error=" + kind} {
		if !strings.Contains(output, safe) {
			t.Errorf("output missing %q: %s", safe, output)
		}
	}
	if collection != "" && !strings.Contains(output, "collection="+collection) {
		t.Errorf("output missing collection: %s", output)
	}
}

func privateCommandFailure() bson.D {
	return bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 123}, {Key: "codeName", Value: privateDetail}, {Key: "errmsg", Value: privateDetail}}
}

func TestFailureLogs(t *testing.T) {
	ctx := context.Background()
	filter := bson.M{"value": "filter-marker"}
	update := bson.M{"$set": bson.M{"value": "secret-marker"}}
	doc := bson.M{"value": "secret-marker"}
	for _, tt := range []struct {
		scope, operation, collection string
		call                         func(Client) error
	}{
		{"MONGO_FIND", "find", "items", func(c Client) error { _, e := c.Find(ctx, "items", filter, nil); return e }},
		{"MONGO_FINDONE", "findOne", "items", func(c Client) error { _, e := c.FindOne(ctx, "items", filter, nil); return e }},
		{"MONGO_COUNTDOCUMENTS", "countDocuments", "items", func(c Client) error { _, e := c.CountDocuments(ctx, "items", filter); return e }},
		{"MONGO_AGGREGATE", "aggregate", "items", func(c Client) error {
			_, e := c.Aggregate(ctx, "items", []interface{}{bson.M{"$match": filter}})
			return e
		}},
		{"MONGO_INSERTONE", "insertOne", "items", func(c Client) error { _, e := c.InsertOne(ctx, "items", doc); return e }},
		{"MONGO_INSERTMANY", "insertMany", "items", func(c Client) error { _, _, e := c.InsertMany(ctx, "items", []interface{}{doc}, false); return e }},
		{"MONGO_UPDATEONE", "updateOne", "items", func(c Client) error { _, e := c.UpdateOne(ctx, "items", filter, update); return e }},
		{"MONGO_UPDATEONE", "updateOne", "items", func(c Client) error { _, e := c.UpdateOneResult(ctx, "items", filter, update); return e }},
		{"MONGO_UPDATEMANY", "updateMany", "items", func(c Client) error { _, e := c.UpdateMany(ctx, "items", filter, update); return e }},
		{"MONGO_UPDATEMANY", "updateMany", "items", func(c Client) error { _, e := c.UpdateManyResult(ctx, "items", filter, update); return e }},
		{"MONGO_DELETEONE", "deleteOne", "items", func(c Client) error { _, e := c.DeleteOne(ctx, "items", filter); return e }},
		{"MONGO_DELETEMANY", "deleteMany", "items", func(c Client) error { _, e := c.DeleteMany(ctx, "items", filter); return e }},
		{"MONGO_REPLACEONE", "replaceOne", "items", func(c Client) error { _, e := c.ReplaceOne(ctx, "items", filter, doc); return e }},
		{"MONGO_FINDONEANDUPDATE", "findOneAndUpdate", "items", func(c Client) error { _, e := c.FindOneAndUpdate(ctx, "items", filter, update); return e }},
		{"MONGO_CREATE_INDEX", "createIndex", "items", func(c Client) error {
			_, e := c.CreateIndex(ctx, "items", bson.D{{Key: "value", Value: 1}}, nil)
			return e
		}},
		{"MONGO_CREATE_TTL_INDEX", "createTTLIndex", "items", func(c Client) error { return c.CreateTTLIndex(ctx, "items", "value", 60) }},
		{"MONGO_ENSURE_INDEX", "ensureIndex", "items", func(c Client) error {
			_, e := c.EnsureIndex(ctx, "items", Index{Name: "secret-marker", Keys: []Key{{Field: "value", Order: 1}}})
			return e
		}},
		{"MONGO_FSLIST", "fsList", "fs.files", func(c Client) error { _, e := c.FSlist(ctx, filter, "value", 1, 0, 1); return e }},
		{"MONGO_FSGET_DLOAD", "fsGet", "", func(c Client) error { _, e := c.FSget("file-marker.txt"); return e }},
	} {
		t.Run(tt.scope+tt.operation, func(t *testing.T) {
			connection, _ := mockMongo(t, privateCommandFailure())
			logger, _ := log.New("standard")
			c := Client{Connection: connection, Db: connection.Database("test"), log: logger}
			var got error
			output := logOutput(t, func() { got = tt.call(c) })
			assertSafeLog(t, output, tt.scope, tt.operation, tt.collection, "123")
			var command mongo.CommandError
			if !errors.As(got, &command) || command.Code != 123 || command.Message != privateDetail || command.Name != privateDetail {
				t.Fatalf("returned error lost detail: %T %v", got, got)
			}
			want := errors.New(privateDetail)
			opts := options.Client()
			opts.Deployment = &failingSelection{drivertest.NewMockDeployment(), want} //nolint:staticcheck // In-memory driver test hook.
			direct, err := mongo.Connect(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = direct.Disconnect(context.Background()) })
			c = Client{Connection: direct, Db: direct.Database("test"), log: logger}
			output = logOutput(t, func() { got = tt.call(c) })
			if tt.operation == "fsGet" {
				// GridFS itself wraps file-document decode failures; preserve that exact value.
				_, expected := direct.Database("test").GridFSBucket().DownloadToStreamByName(ctx, "file-marker.txt", &bytes.Buffer{})
				if !reflect.DeepEqual(got, expected) || !errors.Is(got, want) {
					t.Fatalf("GridFS error changed: %v, want %v", got, expected)
				}
			} else if got != want {
				t.Fatalf("returned error is not the original: %T %v", got, got)
			}
			assertSafeLog(t, output, tt.scope, tt.operation, tt.collection, "unknown")
		})
	}
}

type failingSelection struct {
	*drivertest.MockDeployment
	err error
}

func (d *failingSelection) SelectServer(_ context.Context, _ description.ServerSelector) (driver.Server, error) {
	return nil, d.err
}

func TestStartupPingLog(t *testing.T) {
	want := errors.New(privateDetail)
	opts := options.Client()
	opts.Deployment = &failingSelection{drivertest.NewMockDeployment(), want} //nolint:staticcheck // In-memory driver test hook.
	var got error
	output := logOutput(t, func() {
		_, got = newClientWithOptions(context.Background(), "mongodb://host-marker.invalid/test", true, opts)
	})
	if got != want {
		t.Fatalf("ping returned %T %v, want original error", got, got)
	}
	assertSafeLog(t, output, "MONGO_PING", "ping", "", "unknown")
}

func TestFileReadFailureLog(t *testing.T) {
	for _, kind := range []string{"not_found", "permission"} {
		t.Run(kind, func(t *testing.T) {
			connection, _ := mockMongo(t)
			logger, _ := log.New("standard")
			c := Client{Db: connection.Database("test"), log: logger}
			filename := filepath.Join(t.TempDir(), "file-marker.txt")
			if kind == "permission" {
				if os.Getuid() == 0 {
					t.Skip("root bypasses file permissions")
				}
				if err := os.WriteFile(filename, []byte("secret-marker"), 0o000); err != nil {
					t.Fatal(err)
				}
			}
			_, want := os.ReadFile(filename)
			var got error
			output := logOutput(t, func() { _, got = c.FSset(filename) })
			if want == nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("FSset changed read error: %v, want %v", got, want)
			}
			assertSafeLog(t, output, "MONGO_FSSET_READ", "fsSetRead", "", kind)
			if strings.Contains(output, filename) {
				t.Fatalf("output leaked local path: %s", output)
			}
		})
	}
}

func TestStartupTypedFailureLogs(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 27017}, Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}
	for _, tt := range []struct {
		name         string
		err          error
		kind, legacy string
	}{
		{"dns-not-found", &net.DNSError{Name: privateDetail, Err: privateDetail, IsNotFound: true}, "host_not_found", "unknown"},
		{"dns-other", &net.DNSError{Name: privateDetail, Err: privateDetail}, "unknown", "unknown"},
		{"selection-dns-not-found", topology.ServerSelectionError{Wrapped: context.DeadlineExceeded, Desc: description.Topology{Servers: []description.Server{{LastError: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Name: privateDetail, Err: privateDetail, IsNotFound: true}}}}}}, "host_not_found", "timeout"},
		{"timeout", topology.ServerSelectionError{Wrapped: context.DeadlineExceeded}, "timeout", "timeout"},
		{"auth", topology.ConnectionError{ConnectionID: privateDetail, Wrapped: &auth.Error{}}, "authentication_failed", "unknown"},
		{"refused", topology.ConnectionError{ConnectionID: privateDetail, Wrapped: refused}, "connection_refused", "unknown"},
		{"auth-code", mongo.CommandError{Code: 18, Name: privateDetail, Message: privateDetail}, "authentication_failed", "18"},
		{"driver-auth-code", driver.Error{Code: 18, Name: privateDetail, Message: privateDetail}, "authentication_failed", "unknown"},
		{"selection-auth", topology.ServerSelectionError{Wrapped: context.DeadlineExceeded, Desc: description.Topology{Servers: []description.Server{{LastError: topology.ConnectionError{Wrapped: &auth.Error{}}}}}}, "authentication_failed", "timeout"},
		{"selection-refused", topology.ServerSelectionError{Wrapped: context.DeadlineExceeded, Desc: description.Topology{Servers: []description.Server{{LastError: errors.New(privateDetail)}, {LastError: topology.ConnectionError{Wrapped: refused}}}}}, "connection_refused", "timeout"},
		{"selection-opaque", topology.ServerSelectionError{Wrapped: context.DeadlineExceeded, Desc: description.Topology{Servers: []description.Server{{LastError: errors.New("authentication failed connection refused " + privateDetail)}}}}, "timeout", "timeout"},
		{"permission", &os.PathError{Op: "open", Path: privateDetail, Err: os.ErrPermission}, "permission", "unknown"},
		{"missing", &os.PathError{Op: "open", Path: privateDetail, Err: os.ErrNotExist}, "not_found", "unknown"},
		{"opaque", errors.New("authentication failed connection refused " + privateDetail), "unknown", "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Exercise the constructor through mongo.Connect and Ping, not just the classifier.
			want := fmt.Errorf("%s: %w", privateDetail, tt.err)
			opts := options.Client()
			opts.Deployment = &failingSelection{drivertest.NewMockDeployment(), want} //nolint:staticcheck // In-memory driver test hook.
			var got error
			output := logOutput(t, func() {
				_, got = newClientWithOptions(context.Background(), "mongodb://host-marker.invalid/test", true, opts)
			})
			if tt.name == "driver-auth-code" {
				// The public driver converts driver.Error to mongo.CommandError.
				// Compare against Ping itself to preserve that existing conversion.
				baselineOptions := options.Client()
				baselineOptions.Deployment = &failingSelection{drivertest.NewMockDeployment(), want} //nolint:staticcheck // In-memory driver test hook.
				baseline, err := mongo.Connect(baselineOptions)
				if err != nil {
					t.Fatal(err)
				}
				expected := baseline.Ping(context.Background(), nil)
				_ = baseline.Disconnect(context.Background())
				if !reflect.DeepEqual(got, expected) {
					t.Fatalf("ping changed driver error: %v, want %v", got, expected)
				}
			} else if got != want {
				t.Fatalf("returned error = %T %v; want identical error", got, got)
			}
			assertSafeLog(t, output, "MONGO_PING", "ping", "", tt.kind)
			if legacy := errorType(want, false); legacy != tt.legacy {
				t.Fatalf("legacy classification = %s, want %s", legacy, tt.legacy)
			}
		})
	}
}

func TestConnectAndSessionFailureLogs(t *testing.T) {
	opts := options.Client().SetServerMonitoringMode(privateDetail)
	_, want := mongo.Connect(opts.ApplyURI("mongodb://host-marker.invalid/test"))
	var got error
	output := logOutput(t, func() {
		_, got = newClientWithOptions(context.Background(), "mongodb://host-marker.invalid/test", true, opts)
	})
	if want == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("connect error = %v, want %v", got, want)
	}
	assertSafeLog(t, output, "MONGO_NEW", "connect", "", "unknown")
	want = errors.New(privateDetail)
	logger, _ := log.New("standard")
	output = logOutput(t, func() {
		_, got = (Client{log: logger}).transaction(nil, 10, func() (*mongo.Session, error) { return nil, want })
	})
	if got != want {
		t.Fatalf("StartSession error = %v, want same %v", got, want)
	}
	assertSafeLog(t, output, "MONGO_TRANSACTION", "transaction", "", "unknown")
}

func TestCursorFailureLogs(t *testing.T) {
	first := bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{{Key: "id", Value: int64(1)}, {Key: "ns", Value: "test.items"}, {Key: "firstBatch", Value: bson.A{bson.D{{Key: "value", Value: "secret-marker"}}}}}}}
	for _, aggregate := range []bool{false, true} {
		t.Run(fmt.Sprint(aggregate), func(t *testing.T) {
			connection, _ := mockMongo(t, first, privateCommandFailure(), bson.D{{Key: "ok", Value: 1}})
			logger, _ := log.New("standard")
			c := Client{Db: connection.Database("test"), log: logger}
			var got error
			output := logOutput(t, func() {
				if aggregate {
					_, got = c.Aggregate(context.Background(), "items", []interface{}{bson.M{"$match": bson.M{"value": "filter-marker"}}})
				} else {
					_, got = c.Find(context.Background(), "items", bson.M{"value": "filter-marker"}, nil)
				}
			})
			operation, scope := "find", "MONGO_CURSOR"
			if aggregate {
				operation, scope = "aggregate", "MONGO_AGGREGATE_CURSOR"
			}
			assertSafeLog(t, output, scope, operation, "items", "123")
			var command mongo.CommandError
			if !errors.As(got, &command) || command.Message != privateDetail || command.Code != 123 {
				t.Fatalf("cursor changed returned error: %v", got)
			}
		})
	}
}

func TestBulkFailureLogs(t *testing.T) {
	for _, field := range []string{"writeErrors", "writeConcernError"} {
		t.Run(field, func(t *testing.T) {
			detail := bson.D{{Key: "code", Value: 11000}, {Key: "codeName", Value: privateDetail}, {Key: "errmsg", Value: privateDetail}, {Key: "index", Value: 0}}
			var value any = detail
			if field == "writeErrors" {
				value = bson.A{detail}
			}
			reply := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 0}, {Key: field, Value: value}}
			baseline, _ := mockMongo(t, reply)
			docs := []interface{}{bson.M{"_id": "secret-marker"}}
			_, want := baseline.Database("test").Collection("items").InsertMany(context.Background(), docs)
			connection, _ := mockMongo(t, reply)
			logger, _ := log.New("standard")
			var got error
			output := logOutput(t, func() {
				_, _, got = (Client{Db: connection.Database("test"), log: logger}).InsertMany(context.Background(), "items", docs, true)
			})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("bulk error differs from driver: %v, want %v", got, want)
			}
			assertSafeLog(t, output, "MONGO_INSERTMANY", "insertMany", "items", "11000")
		})
	}
}

func TestGridFSUploadFailureLogs(t *testing.T) {
	// A non-empty files collection avoids index creation during stream opening.
	existing := bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.fs.files"}, {Key: "firstBatch", Value: bson.A{bson.D{{Key: "_id", Value: 1}}}}}}}
	success := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}}
	for _, tt := range []struct {
		phase   string
		size    int
		replies []bson.D
	}{
		{"Open", 1, []bson.D{privateCommandFailure()}},
		{"Upload", 16 * 1024 * 1024, []bson.D{existing, privateCommandFailure(), success, success}},
		{"Close", 1, []bson.D{existing, privateCommandFailure()}},
		{"CloseMetadata", 0, []bson.D{existing, privateCommandFailure()}},
		{"Success", 1, []bson.D{existing, success, success}},
	} {
		t.Run(tt.phase, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "file-marker.txt")
			data := make([]byte, tt.size)
			copy(data, "secret-marker")
			if err := os.WriteFile(filename, data, 0o600); err != nil {
				t.Fatal(err)
			}
			connection, _ := mockMongo(t, tt.replies...)
			logger, _ := log.New("standard")
			var got error
			var size int
			output := logOutput(t, func() { size, got = (Client{Db: connection.Database("test"), log: logger}).FSset(filename) })
			if tt.phase == "Success" {
				if got != nil || size != tt.size || output != "" {
					t.Fatalf("upload = %d, %v, output %s", size, got, output)
				}
				return
			}
			phase := tt.phase
			if phase == "CloseMetadata" {
				phase = "Close"
			}
			collection := ""
			if phase == "Upload" {
				collection = "fs.chunks"
			}
			assertSafeLog(t, output, "MONGO_FSSET_"+strings.ToUpper(phase), "fsSet"+phase, collection, "123")
			var command mongo.CommandError
			if !errors.As(got, &command) || command.Message != privateDetail || command.Code != 123 || size != -1 {
				t.Fatalf("upload error changed: %v", got)
			}
			if strings.Contains(output, filename) {
				t.Fatalf("output leaked path: %s", output)
			}
		})
	}
}

func TestGridFSDownloadSuccess(t *testing.T) {
	reply := bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.fs.files"}, {Key: "firstBatch", Value: bson.A{bson.D{{Key: "_id", Value: 1}, {Key: "length", Value: int64(0)}, {Key: "chunkSize", Value: int32(1024)}}}}}}}
	connection, _ := mockMongo(t, reply)
	result, err := (Client{Db: connection.Database("test")}).FSget("file-marker.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(result)
	if err != nil || len(data) != 0 {
		t.Fatalf("download = %q, %v", data, err)
	}
}

func TestGridFSDownloadChunkFailureLog(t *testing.T) {
	metadata := bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.fs.files"}, {Key: "firstBatch", Value: bson.A{bson.D{{Key: "_id", Value: 1}, {Key: "length", Value: int64(1)}, {Key: "chunkSize", Value: int32(1024)}}}}}}}
	connection, _ := mockMongo(t, metadata, privateCommandFailure())
	logger, _ := log.New("standard")
	var got error
	output := logOutput(t, func() { _, got = (Client{Db: connection.Database("test"), log: logger}).FSget("file-marker.txt") })
	assertSafeLog(t, output, "MONGO_FSGET_DLOAD", "fsGet", "", "123")
	var command mongo.CommandError
	if !errors.As(got, &command) || command.Message != privateDetail || command.Code != 123 {
		t.Fatalf("download chunk error changed: %v", got)
	}
}

func TestWriteFailureLogs(t *testing.T) {
	ctx := context.Background()
	rejected := bson.D{{Key: "_id", Value: "secret-marker"}, {Key: "value", Value: privateDetail}}
	filter := bson.M{"value": "filter-marker"}
	update := bson.M{"$set": rejected}
	for _, code := range []int{121, 11000} {
		for _, tt := range []struct {
			name, operation, scope string
			skipDuplicate, index   bool
			call                   func(Client, bool) error
		}{
			{"InsertOne", "insertOne", "MONGO_INSERTONE", true, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").InsertOne(ctx, rejected)
					return e
				}
				_, e := c.InsertOne(ctx, "items", rejected)
				return e
			}},
			{"UpdateOne", "updateOne", "MONGO_UPDATEONE", true, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").UpdateOne(ctx, filter, update)
					return e
				}
				_, e := c.UpdateOne(ctx, "items", filter, update)
				return e
			}},
			{"UpdateOneResult", "updateOne", "MONGO_UPDATEONE", true, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").UpdateOne(ctx, filter, update)
					return e
				}
				_, e := c.UpdateOneResult(ctx, "items", filter, update)
				return e
			}},
			{"UpsertOne", "updateOne", "MONGO_UPDATEONE", true, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
					return e
				}
				_, e := c.UpsertOne(ctx, "items", filter, update)
				return e
			}},
			{"InsertMany", "insertMany", "MONGO_INSERTMANY", false, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").InsertMany(ctx, []interface{}{rejected})
					return e
				}
				_, _, e := c.InsertMany(ctx, "items", []interface{}{rejected}, true)
				return e
			}},
			{"UpdateMany", "updateMany", "MONGO_UPDATEMANY", false, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").UpdateMany(ctx, filter, update)
					return e
				}
				_, e := c.UpdateMany(ctx, "items", filter, update)
				return e
			}},
			{"ReplaceOne", "replaceOne", "MONGO_REPLACEONE", false, false, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").ReplaceOne(ctx, filter, rejected)
					return e
				}
				_, e := c.ReplaceOne(ctx, "items", filter, rejected)
				return e
			}},
			{"CreateIndex", "createIndex", "MONGO_CREATE_INDEX", false, true, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "value", Value: 1}}})
					return e
				}
				_, e := c.CreateIndex(ctx, "items", bson.D{{Key: "value", Value: 1}}, nil)
				return e
			}},
			{"CreateTTLIndex", "createTTLIndex", "MONGO_CREATE_TTL_INDEX", false, true, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "value", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(60)})
					return e
				}
				return c.CreateTTLIndex(ctx, "items", "value", 60)
			}},
			{"EnsureIndex", "ensureIndex", "MONGO_ENSURE_INDEX", false, true, func(c Client, direct bool) error {
				if direct {
					_, e := c.Db.Collection("items").Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "value", Value: 1}}})
					return e
				}
				_, e := c.EnsureIndex(ctx, "items", Index{Keys: []Key{{Field: "value", Order: 1}}})
				return e
			}},
		} {
			t.Run(fmt.Sprintf("%s/%d", tt.name, code), func(t *testing.T) {
				details := bson.D{{Key: "failingDocumentId", Value: "secret-marker"}, {Key: "details", Value: bson.D{{Key: "rejectedDocument", Value: rejected}}}}
				reply := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 0}, {Key: "writeErrors", Value: bson.A{bson.D{{Key: "index", Value: 0}, {Key: "code", Value: code}, {Key: "errmsg", Value: "write rejected"}, {Key: "errInfo", Value: details}}}}}
				if tt.index {
					reply = bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: code}, {Key: "errmsg", Value: privateDetail}}
				}
				baseline, _ := mockMongo(t, reply)
				want := tt.call(Client{Db: baseline.Database("test")}, true)
				if want == nil || !strings.Contains(want.Error(), "secret-marker") {
					t.Fatalf("driver error text must contain secret: %v", want)
				}
				connection, _ := mockMongo(t, reply)
				logger, _ := log.New("standard")
				var got error
				output := logOutput(t, func() { got = tt.call(Client{Db: connection.Database("test"), log: logger}, false) })
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("returned error differs from driver: %v, want %v", got, want)
				}
				if !tt.index {
					var info bson.Raw
					var single mongo.WriteException
					var bulk mongo.BulkWriteException
					switch {
					case errors.As(got, &single):
						info = single.WriteErrors[0].Details
					case errors.As(got, &bulk):
						info = bulk.WriteErrors[0].Details
					default:
						t.Fatal("missing typed write error")
					}
					if !bytes.Contains(info, []byte("secret-marker")) || !bytes.Contains(info, []byte(privateDetail)) {
						t.Fatal("returned raw Details lost rejected document")
					}
				}
				if code == 11000 && tt.skipDuplicate {
					if output != "" {
						t.Fatalf("expected duplicate logged: %s", output)
					}
					return
				}
				assertSafeLog(t, output, tt.scope, tt.operation, "items", strconv.Itoa(code))
				var line log.Line
				if err := json.Unmarshal([]byte(output), &line); err != nil {
					t.Fatal(err)
				}
				expectedMessage := fmt.Sprintf("operation=%s collection=items error=%d", tt.operation, code)
				if line.Scope != tt.scope || line.Msg != expectedMessage {
					t.Fatalf("unexpected log fields: %s %s", line.Scope, line.Msg)
				}
			})
		}
	}
}
