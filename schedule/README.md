# Schedule

The `schedule` package calculates occurrences from explicit instants. Resolve
local dates to instants before calling it. `Once` returns an occurrence only
when it is strictly after the cutoff; `Every` returns the first interval
occurrence strictly after the cutoff. Nonpositive intervals produce no result.

Intervals measure elapsed time. Across daylight saving changes, an hourly
schedule skips a missing local hour and includes both instants of a repeated
hour. This differs from scheduling by local wall-clock time.

```go
next, ok := schedule.Every(start, time.Hour, time.Now())
```

The schedule module requires Go 1.26.0.
