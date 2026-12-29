package mongo

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestObjectIDAlias(t *testing.T) {
	acceptsObjectID(ObjectID{})
	acceptsObjectID(bson.ObjectID{})
}

func acceptsObjectID(bson.ObjectID) {}

func TestNewObjectID(t *testing.T) {
	first := NewObjectID()
	second := NewObjectID()
	if first == (ObjectID{}) {
		t.Fatal("NewObjectID() returned a zero ID")
	}
	if second == (ObjectID{}) {
		t.Fatal("second NewObjectID() returned a zero ID")
	}
	if first == second {
		t.Fatal("NewObjectID() returned the same ID twice")
	}
}

func TestObjectIDFromHex(t *testing.T) {
	want := NewObjectID()
	got, err := ObjectIDFromHex(want.Hex())
	if err != nil {
		t.Fatalf("ObjectIDFromHex() error = %v", err)
	}
	if got != want {
		t.Fatalf("ObjectIDFromHex() = %v, want %v", got, want)
	}
}

func TestObjectIDFromHexInvalid(t *testing.T) {
	for _, input := range []string{"short", "zzzzzzzzzzzzzzzzzzzzzzzz"} {
		_, gotErr := ObjectIDFromHex(input)
		_, wantErr := bson.ObjectIDFromHex(input)
		if gotErr == nil {
			t.Errorf("ObjectIDFromHex(%q) returned no error", input)
		}
		if gotErr == nil || wantErr == nil || gotErr.Error() != wantErr.Error() {
			t.Errorf("ObjectIDFromHex(%q) error = %v, driver's error = %v", input, gotErr, wantErr)
		}
	}
}
