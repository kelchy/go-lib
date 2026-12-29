// Command example demonstrates a fallback cache in front of a source
// that starts failing.
//
// Run with: go run ./example
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kelchy/go-lib/cache"
)

func main() {
	down := false
	c, err := cache.New(cache.Config[string, string]{
		Mode:    cache.Fallback,
		Timeout: time.Second,
		Load: func(_ context.Context, key string) (string, error) {
			if down {
				return "", errors.New("source down")
			}
			return "config for " + key, nil
		},
	})
	if err == nil {
		ctx := context.Background()
		v, _ := c.Get(ctx, "tenant-1")
		fmt.Println(v)
		down = true
		v, _ = c.Get(ctx, "tenant-1")
		fmt.Println("fallback:", v)
	}
}
