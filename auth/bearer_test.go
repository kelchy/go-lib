package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestBearerTokenBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const skew = time.Minute
		now := time.Now()
		first := BearerToken{"first", now.Add(2 * skew)}
		second := BearerToken{"second", now.Add(3 * skew)}
		tokens := []BearerToken{
			{"missing expiry", time.Time{}}, {"expired", now.Add(-time.Second)},
			{"boundary", now.Add(skew)}, {"", first.ExpiresAt}, {"  ", first.ExpiresAt},
			first, second, first,
		}
		source := func(context.Context) (BearerToken, error) {
			token := tokens[0]
			tokens = tokens[1:]
			return token, nil
		}
		if _, err := NewBearerTokenCache(nil, 0); err == nil {
			t.Fatal("accepted nil source")
		}
		if _, err := NewBearerTokenCache(source, -1); err == nil {
			t.Fatal("accepted negative skew")
		}
		cache, err := NewBearerTokenCache(source, skew)
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		for range 5 {
			if got, err := cache.Token(ctx); err == nil || got != (BearerToken{}) {
				t.Fatal("accepted invalid token")
			}
		}
		check := func(want BearerToken) {
			t.Helper()
			if got, err := cache.Token(ctx); err != nil || got != want {
				t.Fatalf("unexpected token or error %v", err)
			}
		}
		check(first)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := cache.Token(canceled); err != context.Canceled {
			t.Fatal("canceled caller received cached token")
		}
		time.Sleep(skew - time.Nanosecond)
		check(first)
		time.Sleep(time.Nanosecond)
		check(second)
		if cache.Invalidate(first.Value) || cache.Invalidate("") {
			t.Fatal("stale rejection cleared replacement")
		}
		check(second)
		if !cache.Invalidate(second.Value) || cache.Invalidate(second.Value) {
			t.Fatal("expected exactly one invalidation")
		}
		// At this point first is exactly at the skew boundary.
		if _, err := cache.Token(ctx); err == nil || len(tokens) != 0 {
			t.Fatal("expected fresh lookup and rejection")
		}
	})
}

func TestBearerTokenSharedRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const secret = "sensitive-credential"
		token := BearerToken{secret, time.Now().Add(time.Hour)}
		release := make(chan struct{})
		calls := 0
		cache, _ := NewBearerTokenCache(func(ctx context.Context) (BearerToken, error) {
			calls++
			<-release
			if ctx.Err() != nil {
				t.Error("remaining waiters lost their refresh")
			}
			if calls == 1 {
				return token, errors.New(secret)
			}
			return token, nil
		}, 0)
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			if _, err := cache.Token(ctx); err != context.Canceled {
				t.Error("first waiter did not cancel")
			}
		}()
		synctest.Wait()
		for range 16 {
			go func() {
				got, err := cache.Token(t.Context())
				if got != (BearerToken{}) || err == nil || strings.Contains(err.Error(), secret) {
					t.Error("expected redacted failure")
				}
			}()
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if calls != 1 {
			t.Fatal("refresh was not shared")
		}
		if got, err := cache.Token(t.Context()); err != nil || got != token || calls != 2 {
			t.Fatal("retry failed")
		}
		for _, value := range []any{token, cache} {
			data, err := json.Marshal(value)
			if err != nil || strings.Contains(fmt.Sprintf("%v %+v %#v %s", value, value, value, data), secret) {
				t.Error("credential redaction failed")
			}
		}
	})
}

func TestBearerTokenAbandonedRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		stopped := make(chan struct{})
		calls := 0
		cache, _ := NewBearerTokenCache(func(ctx context.Context) (BearerToken, error) {
			calls++
			if calls == 1 {
				<-ctx.Done()
				close(stopped)
				<-release
				return BearerToken{"late", time.Now().Add(time.Hour)}, nil
			}
			return BearerToken{"current", time.Now().Add(time.Hour)}, nil
		}, 0)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := cache.Token(ctx); err != context.DeadlineExceeded {
			t.Fatal("expected timeout")
		}
		<-stopped
		if _, err := cache.Token(t.Context()); err != nil {
			t.Fatal(err)
		}
		close(release)
		for range 16 {
			go func() {
				cache.Invalidate("late")
				if got, err := cache.Token(t.Context()); err != nil || got.Value != "current" {
					t.Error("late result replaced current token")
				}
			}()
		}
		synctest.Wait()
		if calls != 2 || !cache.Invalidate("current") {
			t.Fatal("abandoned refresh changed cache")
		}
	})
}
