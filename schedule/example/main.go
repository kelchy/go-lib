// Command example demonstrates one-time and recurring schedules.
//
// Run with: go run ./example
package main

import (
	"fmt"
	"time"

	"github.com/kelchy/go-lib/schedule"
)

func main() {
	const layout = "2006-01-02 15:04"
	start := time.Date(2026, time.April, 5, 9, 0, 0, 0, time.UTC)
	cutoff := start.Add(90 * time.Minute)
	if next, ok := schedule.Once(cutoff.Add(15*time.Minute), cutoff); ok {
		fmt.Println("once:", next.Format(layout), "UTC")
	}

	// Every returns a boundary strictly after the cutoff. Intervals measure
	// elapsed time from start, rather than resetting at local clock hours.
	if next, ok := schedule.Every(start, 45*time.Minute, cutoff); ok {
		fmt.Println("every 45m:", next.Format(layout), "UTC")
	}
}
