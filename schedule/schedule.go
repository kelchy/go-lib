// Package schedule calculates occurrences from explicit instants.
// Callers resolve local dates to instants before scheduling. Comparisons
// ignore monotonic clock readings. Once retains the location of at,
// and Every retains the location of start.
package schedule

import "time"

// Once returns at if it is strictly after the cutoff, or the zero time
// and false if the occurrence has passed or equals the cutoff.
func Once(at, cutoff time.Time) (time.Time, bool) {
	at = at.Round(0)
	if !at.After(cutoff) {
		return time.Time{}, false
	}
	return at, true
}

// Every returns the first occurrence strictly after cutoff in a sequence
// beginning at start. A nonpositive interval returns the zero time and false.
// Intervals measure elapsed time, so an hourly sequence skips missing local
// hours and includes both instants of a repeated hour during DST changes.
func Every(start time.Time, interval time.Duration, cutoff time.Time) (time.Time, bool) {
	cutoff = cutoff.Round(0)
	if interval <= 0 {
		return time.Time{}, false
	}
	start = start.Round(0)
	if start.After(cutoff) {
		return start, true
	}

	// Sub saturates for spans over about 292 years. Advance by whole
	// intervals until the remaining span fits in a duration.
	elapsed := cutoff.Sub(start)
	for elapsed == time.Duration(1<<63-1) {
		start = start.Add(elapsed - elapsed%interval)
		elapsed = cutoff.Sub(start)
	}
	return cutoff.In(start.Location()).Add(interval - elapsed%interval), true
}
