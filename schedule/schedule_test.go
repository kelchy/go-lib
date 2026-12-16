package schedule_test

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/kelchy/go-lib/schedule"
)

func TestOnce(t *testing.T) {
	at := time.Date(2026, 5, 1, 9, 0, 0, 1, time.FixedZone("east", 8*3600))
	for _, delta := range []time.Duration{-1, 0, 1} {
		got, ok := schedule.Once(at, at.UTC().Add(delta))
		want := time.Time{}
		if delta < 0 {
			want = at
		}
		if got != want || ok != (delta < 0) {
			t.Errorf("cutoff offset %v: got %v, %t, want %v, %t", delta, got, ok, want, delta < 0)
		}
	}
}

func TestOnceMonotonic(t *testing.T) {
	at := time.Now().Add(time.Second)
	got, ok := schedule.Once(at, time.Now())
	want := at.Round(0)
	if !ok || got != want {
		t.Fatalf("got %v, %t, want wall-only %v, true", got, ok, want)
	}
}

func TestEvery(t *testing.T) {
	start := time.Date(2026, 5, 1, 9, 0, 0, 123, time.FixedZone("west", -7*3600))
	for _, tc := range []struct {
		name             string
		interval, offset time.Duration
		want             time.Time
		ok               bool
	}{
		{"negative", -1, -1, time.Time{}, false},
		{"zero", 0, 0, time.Time{}, false},
		{"before", time.Hour, -1, start, true},
		{"start", time.Hour, 0, start.Add(time.Hour), true},
		{"just before", time.Hour, 2*time.Hour - 1, start.Add(2 * time.Hour), true},
		{"exact", time.Hour, 2 * time.Hour, start.Add(3 * time.Hour), true},
		{"just after", time.Hour, 2*time.Hour + 1, start.Add(3 * time.Hour), true},
		{"nanosecond", 1, 24 * time.Hour, start.Add(24*time.Hour + 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := schedule.Every(start, tc.interval, start.UTC().Add(tc.offset))
			if got != tc.want || ok != tc.ok {
				t.Fatalf("got %v, %t, want %v, %t", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestEveryLongSpan(t *testing.T) {
	cutoff := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	got, ok := schedule.Every(time.Time{}, 24*time.Hour, cutoff)
	if !ok || got != cutoff.Add(12*time.Hour) {
		t.Fatalf("got %v, %t, want next midnight", got, ok)
	}
}

func TestEveryMonotonic(t *testing.T) {
	start := time.Now().Round(0).Add(-time.Hour)
	cutoff := time.Now()
	wallCutoff := cutoff.Round(0)
	got, ok := schedule.Every(start, time.Hour, cutoff)
	want := wallCutoff.Add(time.Hour - wallCutoff.Sub(start)%time.Hour)
	if !ok || got != want {
		t.Fatalf("got %v, %t, want wall-only %v, true", got, ok, want)
	}
}

func TestEveryDST(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ start, want string }{
		{"2025-03-09T01:30:00-05:00", "2025-03-09T03:30:00-04:00"},
		{"2025-11-02T01:30:00-04:00", "2025-11-02T01:30:00-05:00"},
	} {
		start, err := time.Parse(time.RFC3339, tc.start)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := schedule.Every(start.In(zone), time.Hour, start.UTC())
		if !ok || got.Location() != zone || got.Format(time.RFC3339) != tc.want {
			t.Errorf("after %s: got %v, %t, want %s", tc.start, got, ok, tc.want)
		}
	}
}
