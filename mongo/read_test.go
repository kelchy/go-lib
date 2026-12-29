package mongo

import (
	"context"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type projectedItem struct {
	Name   string `bson:"name"`
	Secret string `bson:"secret"`
}

func cursorWith(docs ...bson.D) bson.D {
	batch := bson.A{}
	for _, doc := range docs {
		batch = append(batch, doc)
	}
	return bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{
		{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.items"}, {Key: "firstBatch", Value: batch},
	}}}
}

func TestFindProjection(t *testing.T) {
	ctx := context.Background()
	// the server applies the projection, so the reply holds only name
	c, sent := watched(t,
		cursorWith(bson.D{{Key: "name", Value: "Ada"}}),
		cursorWith(bson.D{{Key: "name", Value: "Grace"}}),
		cursorWith(bson.D{{Key: "name", Value: "Ada"}}),
		cursorWith(bson.D{{Key: "name", Value: "Ada"}, {Key: "secret", Value: "s3cr3t"}}),
	)

	var items []projectedItem
	err := c.FindInto(ctx, "items", nil, map[string]interface{}{
		"projection": bson.D{{Key: "secret", Value: 0}},
	}, &items)
	if err != nil || len(items) != 1 || items[0].Name != "Ada" || items[0].Secret != "" {
		t.Fatalf("FindInto(projection) = (%+v, %v), want Ada with no secret", items, err)
	}
	if got := sent["find"][0].Lookup("projection", "secret").AsInt64(); got != 0 {
		t.Fatalf("sent projection secret = %d, want 0", got)
	}

	// FindOne takes a bson.M projection the same way
	res, err := c.FindOne(ctx, "items", nil, map[string]interface{}{
		"projection": bson.M{"secret": 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	var item projectedItem
	if err := res.Decode(&item); err != nil || item.Name != "Grace" || item.Secret != "" {
		t.Fatalf("FindOne(projection) = (%+v, %v), want Grace with no secret", item, err)
	}
	if got := sent["find"][1].Lookup("projection", "secret").AsInt64(); got != 0 {
		t.Fatalf("sent FindOne projection secret = %d, want 0", got)
	}

	// a plain map[string]interface{} projection works too: bson.M is a
	// named type, so a map literal is not one
	items = nil
	err = c.FindInto(ctx, "items", nil, map[string]interface{}{
		"projection": map[string]interface{}{"secret": 0},
	}, &items)
	if err != nil || len(items) != 1 || items[0].Name != "Ada" || items[0].Secret != "" {
		t.Fatalf("FindInto(map projection) = (%+v, %v), want Ada with no secret", items, err)
	}
	if got := sent["find"][2].Lookup("projection", "secret").AsInt64(); got != 0 {
		t.Fatalf("sent map projection secret = %d, want 0", got)
	}

	// no projection: whole documents, and none sent
	items = nil
	if err := c.FindInto(ctx, "items", nil, map[string]interface{}{"projection": nil}, &items); err != nil ||
		len(items) != 1 || items[0].Secret != "s3cr3t" {
		t.Fatalf("FindInto(no projection) = (%+v, %v), want the whole document", items, err)
	}
	if _, err := sent["find"][3].LookupErr("projection"); err == nil {
		t.Fatal("FindInto(no projection) sent a projection")
	}
}

func TestFindOptionWrongTypes(t *testing.T) {
	c, sent := watched(t, emptyCursor)
	ctx := context.Background()
	tests := []struct {
		name string
		opt  map[string]interface{}
		want string
	}{
		{"projection", map[string]interface{}{"projection": "secret"}, `"projection" must be bson.D, bson.M or map[string]interface{}`},
		{"skip", map[string]interface{}{"skip": 1}, `"skip" must be int64`},
		{"limit", map[string]interface{}{"limit": "10"}, `"limit" must be int64`},
		{"sorts", map[string]interface{}{"sorts": "name"}, `"sorts" must be bson.D`},
		{"sort", map[string]interface{}{"sort": 1, "order": int64(1)}, `"sort" must be string`},
		{"order", map[string]interface{}{"sort": "name", "order": 1}, `"order" must be int64`},
	}
	for _, tt := range tests {
		var items []projectedItem
		if err := c.FindInto(ctx, "items", nil, tt.opt, &items); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Fatalf("%s: FindInto() = %v, want error containing %q", tt.name, err, tt.want)
		}
		if _, err := c.FindOne(ctx, "items", nil, tt.opt); err == nil || !strings.Contains(err.Error(), tt.want) {
			// limit is a Find-only option, so FindOne ignores it
			if tt.name != "limit" {
				t.Fatalf("%s: FindOne() = %v, want error containing %q", tt.name, err, tt.want)
			}
		}
	}
	// only the FindOne with the ignored limit reached the server
	if len(sent["find"]) != 1 {
		t.Fatalf("sent %d finds, want 1 (wrong types must not reach the server)", len(sent["find"]))
	}
}
