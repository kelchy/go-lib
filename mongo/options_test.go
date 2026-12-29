package mongo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func indexSpec(t *testing.T, cmd bson.Raw) bson.Raw {
	t.Helper()
	indexes, err := cmd.Lookup("indexes").Array().Values()
	if err != nil || len(indexes) != 1 {
		t.Fatalf("indexes = %v, %v; want one index", indexes, err)
	}
	return indexes[0].Document()
}

func TestEnsureIndex(t *testing.T) {
	ok := bson.D{{Key: "ok", Value: 1}}
	c, sent := watched(t, ok, ok, commandError)
	ctx := context.Background()

	// named, unique, partial, compound: keys keep their order
	name, err := c.EnsureIndex(ctx, "deliveries", Index{
		Name:    "claim_due",
		Keys:    []Key{{Field: "state", Order: 1}, {Field: "due", Order: 1}},
		Unique:  true,
		Partial: map[string]any{"state": "queued"},
	})
	if err != nil || name != "claim_due" {
		t.Fatalf("EnsureIndex() = (%q, %v), want (claim_due, nil)", name, err)
	}
	spec := indexSpec(t, sent["createIndexes"][0])
	if got := spec.Lookup("name").StringValue(); got != "claim_due" {
		t.Fatalf("index name = %q, want claim_due", got)
	}
	if !spec.Lookup("unique").Boolean() {
		t.Fatal("index unique not set")
	}
	if got := spec.Lookup("partialFilterExpression", "state").StringValue(); got != "queued" {
		t.Fatalf("partial state = %q, want queued", got)
	}
	keyElems, err := spec.Lookup("key").Document().Elements()
	if err != nil || len(keyElems) != 2 || keyElems[0].Key() != "state" || keyElems[1].Key() != "due" {
		t.Fatalf("index keys = %v, %v; want state then due", keyElems, err)
	}

	// TTL, unnamed: the driver derives the name from the keys
	name, err = c.EnsureIndex(ctx, "sessions", Index{
		Keys:        []Key{{Field: "expires_at", Order: 1}},
		ExpireAfter: 24 * time.Hour,
	})
	if err != nil || name != "expires_at_1" {
		t.Fatalf("EnsureIndex(TTL) = (%q, %v), want (expires_at_1, nil)", name, err)
	}
	spec = indexSpec(t, sent["createIndexes"][1])
	if got := spec.Lookup("expireAfterSeconds").AsInt64(); got != 86400 {
		t.Fatalf("expireAfterSeconds = %d, want 86400", got)
	}

	// a server failure is returned
	if _, err := c.EnsureIndex(ctx, "items", Index{Keys: []Key{{Field: "a", Order: -1}}}); err == nil {
		t.Fatal("EnsureIndex() expected command error")
	}
}

func TestEnsureIndexRejectsBadSpecs(t *testing.T) {
	c, sent := watched(t)
	ctx := context.Background()
	tests := []struct {
		name  string
		index Index
		want  string
	}{
		{"no keys", Index{}, "at least one key"},
		{"empty field", Index{Keys: []Key{{Order: 1}}}, "must not be empty"},
		{"bad order", Index{Keys: []Key{{Field: "a", Order: 2}}}, "must be 1 or -1"},
		{"negative ttl", Index{Keys: []Key{{Field: "a", Order: 1}}, ExpireAfter: -time.Second}, "must not be negative"},
	}
	for _, tt := range tests {
		if _, err := c.EnsureIndex(ctx, "items", tt.index); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Fatalf("%s: EnsureIndex() = %v, want error containing %q", tt.name, err, tt.want)
		}
	}
	if len(sent["createIndexes"]) != 0 {
		t.Fatal("invalid specs must not reach the server")
	}
}

func TestClaimOne(t *testing.T) {
	claimed := bson.D{{Key: "ok", Value: 1}, {Key: "value", Value: bson.D{{Key: "_id", Value: "d1"}, {Key: "state", Value: "sending"}}},
		{Key: "lastErrorObject", Value: bson.D{{Key: "n", Value: 1}, {Key: "updatedExisting", Value: true}}}}
	miss := bson.D{{Key: "ok", Value: 1}, {Key: "value", Value: nil},
		{Key: "lastErrorObject", Value: bson.D{{Key: "n", Value: 0}, {Key: "updatedExisting", Value: false}}}}
	c, sent := watched(t, claimed, claimed, miss)
	ctx := context.Background()
	update := map[string]any{"$set": map[string]any{"state": "sending"}}

	// claim the most overdue queued document and get it back updated
	res, err := c.ClaimOne(ctx, "deliveries", map[string]any{"state": "queued"}, update, ClaimOptions{
		Sort:        []Key{{Field: "due", Order: 1}, {Field: "_id", Order: 1}},
		ReturnAfter: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ID    string `bson:"_id"`
		State string `bson:"state"`
	}
	if err := res.Decode(&doc); err != nil || doc.ID != "d1" || doc.State != "sending" {
		t.Fatalf("ClaimOne() = (%+v, %v), want d1 sending", doc, err)
	}
	cmd := sent["findAndModify"][0]
	if got := strings.Join(sortKeys(t, cmd), ","); got != "due=1,_id=1" {
		t.Fatalf("claim sort = %s, want due=1,_id=1", got)
	}
	if !cmd.Lookup("new").Boolean() {
		t.Fatal("claim must return the updated document")
	}
	if cmd.Lookup("upsert").Boolean() {
		t.Fatal("claim must not upsert by default")
	}

	// no sort, original document, upsert
	if _, err := c.ClaimOne(ctx, "deliveries", map[string]any{"_id": "d1"}, update, ClaimOptions{Upsert: true}); err != nil {
		t.Fatal(err)
	}
	cmd = sent["findAndModify"][1]
	if cmd.Lookup("new").Boolean() || !cmd.Lookup("upsert").Boolean() {
		t.Fatalf("claim new/upsert = %v/%v, want false/true",
			cmd.Lookup("new").Boolean(), cmd.Lookup("upsert").Boolean())
	}

	// a miss is ErrNoDocuments, unlogged
	logged := stderr(t, func() {
		_, err = c.ClaimOne(ctx, "deliveries", map[string]any{"state": "queued"}, update, ClaimOptions{ReturnAfter: true})
	})
	if !errors.Is(err, ErrNoDocuments) || logged != "" {
		t.Fatalf("ClaimOne(miss) = %v, logged %q; want an unlogged ErrNoDocuments", err, logged)
	}

	// a bad sort key never reaches the server
	if _, err := c.ClaimOne(ctx, "deliveries", map[string]any{}, update,
		ClaimOptions{Sort: []Key{{Field: "due", Order: 0}}}); err == nil {
		t.Fatal("ClaimOne() expected sort validation error")
	}
	if len(sent["findAndModify"]) != 3 {
		t.Fatalf("sent %d findAndModify, want 3", len(sent["findAndModify"]))
	}
}
