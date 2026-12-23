package redisstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kelchy/go-lib/cache"
	"github.com/kelchy/go-lib/cache/redisstore"
)

var errBoom = errors.New("boom")

type fakeClient struct {
	data   map[string]string
	getErr error
	setErr error
	delErr error
	keyErr error
}

func newFake() *fakeClient { return &fakeClient{data: map[string]string{}} }

func (f *fakeClient) Get(_ context.Context, key string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	return f.data[key], nil
}

func (f *fakeClient) Set(_ context.Context, key, value string, _ time.Duration) (string, error) {
	if f.setErr != nil {
		return "", f.setErr
	}
	f.data[key] = value
	return "OK", nil
}

func (f *fakeClient) Del(_ context.Context, key string) (int64, error) {
	if f.delErr != nil {
		return 0, f.delErr
	}
	delete(f.data, key)
	return 1, nil
}

func (f *fakeClient) Keys(_ context.Context, match string) ([]string, error) {
	if f.keyErr != nil {
		return nil, f.keyErr
	}
	prefix := strings.TrimSuffix(match, "*")
	var out []string
	for k := range f.data {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

type badCodec struct{}

func (badCodec) Marshal(string) ([]byte, error)   { return nil, errBoom }
func (badCodec) Unmarshal([]byte) (string, error) { return "", errBoom }

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	client := newFake()
	s, err := redisstore.New(redisstore.Config[string, string]{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(ctx, "a"); ok || err != nil {
		t.Fatalf("miss = %v, %v", ok, err)
	}
	at := time.Date(2026, 12, 19, 1, 2, 3, 0, time.UTC)
	if err := s.Set(ctx, "a", cache.Entry[string]{Value: "v", StoredAt: at}); err != nil {
		t.Fatal(err)
	}
	if _, ok := client.data["cache:a"]; !ok {
		t.Fatalf("default prefix not used: %v", client.data)
	}
	e, ok, err := s.Get(ctx, "a")
	if !ok || err != nil || e.Value != "v" || !e.StoredAt.Equal(at) {
		t.Fatalf("get = %+v, %v, %v", e, ok, err)
	}
	if n, err := s.Len(ctx); n != 1 || err != nil {
		t.Fatalf("len = %d, %v", n, err)
	}
	if err := s.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Len(ctx); n != 0 {
		t.Fatalf("len after delete = %d", n)
	}
}

func TestStoreCustomKeyAndPrefix(t *testing.T) {
	client := newFake()
	s, err := redisstore.New(redisstore.Config[int, string]{
		Client: client, Prefix: "cfg:",
		Key: func(k int) string { return "id-" + string(rune('0'+k)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set(context.Background(), 7, cache.Entry[string]{Value: "v"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := client.data["cfg:id-7"]; !ok {
		t.Fatalf("keys = %v", client.data)
	}
}

func TestStoreErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := redisstore.New(redisstore.Config[string, string]{}); err == nil {
		t.Fatal("expected Client required error")
	}
	client := newFake()
	s, err := redisstore.New(redisstore.Config[string, string]{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	client.getErr = errBoom
	if _, _, err := s.Get(ctx, "a"); !errors.Is(err, errBoom) {
		t.Fatalf("get err = %v", err)
	}
	client.getErr = nil
	client.data["cache:bad"] = "not json"
	if _, _, err := s.Get(ctx, "bad"); err == nil {
		t.Fatal("expected envelope decode error")
	}
	client.setErr = errBoom
	if err := s.Set(ctx, "a", cache.Entry[string]{Value: "v"}); !errors.Is(err, errBoom) {
		t.Fatalf("set err = %v", err)
	}
	client.setErr = nil
	client.delErr = errBoom
	if err := s.Delete(ctx, "a"); !errors.Is(err, errBoom) {
		t.Fatalf("delete err = %v", err)
	}
	client.keyErr = errBoom
	if _, err := s.Len(ctx); !errors.Is(err, errBoom) {
		t.Fatalf("len err = %v", err)
	}

	bad, err := redisstore.New(redisstore.Config[string, string]{Client: newFake(), Codec: badCodec{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Set(ctx, "a", cache.Entry[string]{Value: "v"}); !errors.Is(err, errBoom) {
		t.Fatalf("codec marshal err = %v", err)
	}
	// Seed a valid envelope, then fail codec unmarshal.
	good, err := redisstore.New(redisstore.Config[string, string]{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	client.delErr = nil
	client.keyErr = nil
	if err := good.Set(ctx, "a", cache.Entry[string]{Value: "v"}); err != nil {
		t.Fatal(err)
	}
	badSameClient, err := redisstore.New(redisstore.Config[string, string]{Client: client, Codec: badCodec{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := badSameClient.Get(ctx, "a"); !errors.Is(err, errBoom) {
		t.Fatalf("codec unmarshal err = %v", err)
	}
}
