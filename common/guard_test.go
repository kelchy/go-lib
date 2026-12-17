package common

import (
	"errors"
	"testing"
)

func TestGuardAccepted(t *testing.T) {
	type result struct {
		Count int
		Data  *string
	}
	data := "partial data"
	failure := errors.New("operation failed")
	for _, tt := range []struct {
		name  string
		value result
		err   error
	}{
		{name: "success", value: result{Count: 2, Data: &data}},
		{name: "zero success"},
		{name: "zero failure", err: failure},
		{name: "partial failure", value: result{Count: 1, Data: &data}, err: failure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			guardCalls, fnCalls := 0, 0
			for call := 1; call <= 2; call++ {
				got, err := Guard(func() error {
					guardCalls++
					return nil
				}, func() (result, error) {
					if guardCalls != call {
						t.Fatalf("callback ran before guard: guard calls = %d", guardCalls)
					}
					fnCalls++
					return tt.value, tt.err
				})
				if got != tt.value || err != tt.err {
					t.Fatalf("Guard = (%+v, %v), want (%+v, %v)", got, err, tt.value, tt.err)
				}
				if guardCalls != call || fnCalls != call {
					t.Fatalf("guard/callback calls = %d/%d, want %d/%d", guardCalls, fnCalls, call, call)
				}
			}
		})
	}
}

func TestGuardRejected(t *testing.T) {
	failure := errors.New("rejected")
	guardCalls, fnCalls := 0, 0
	guard := func() error {
		guardCalls++
		return failure
	}
	got, err := Guard(guard, func() (*int, error) {
		fnCalls++
		value := 1
		return &value, nil
	})
	if got != nil || err != failure || guardCalls != 1 || fnCalls != 0 {
		t.Fatalf("Guard = (%v, %v), guard/callback calls = %d/%d", got, err, guardCalls, fnCalls)
	}
	if value, err := Guard[int](guard, nil); value != 0 || err != failure || guardCalls != 2 {
		t.Fatalf("Guard with nil callback = (%d, %v), guard calls = %d", value, err, guardCalls)
	}
}

func TestGuardPanics(t *testing.T) {
	marker := &struct{}{}
	for _, source := range []string{"guard", "callback", "nil guard", "nil callback"} {
		t.Run(source, func(t *testing.T) {
			guardCalls, fnCalls := 0, 0
			guard := func() error {
				guardCalls++
				if source == "guard" {
					panic(marker)
				}
				return nil
			}
			fn := func() (int, error) {
				fnCalls++
				panic(marker)
			}
			if source == "nil guard" {
				guard = nil
			}
			if source == "nil callback" {
				fn = nil
			}
			defer func() {
				got := recover()
				if got == nil {
					t.Fatal("Guard did not propagate a panic")
				}
				if (source == "guard" || source == "callback") && got != marker {
					t.Fatalf("panic = %v, want original marker", got)
				}
				wantGuard, wantFn := 1, 0
				if source == "nil guard" {
					wantGuard = 0
				}
				if source == "callback" {
					wantFn = 1
				}
				if guardCalls != wantGuard || fnCalls != wantFn {
					t.Fatalf("guard/callback calls = %d/%d, want %d/%d", guardCalls, fnCalls, wantGuard, wantFn)
				}
			}()
			_, _ = Guard[int](guard, fn)
		})
	}
}
