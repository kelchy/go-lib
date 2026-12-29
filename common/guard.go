package common

// Guard calls guard once. If guard returns an error, Guard returns the zero
// value of T and that error without calling fn. Otherwise it calls fn exactly
// once and returns its value and error unchanged, including partial results.
// Guard does not retry or recover panics from either function. A nil function
// panics if called; fn may be nil when guard rejects the call.
func Guard[T any](guard func() error, fn func() (T, error)) (T, error) {
	if err := guard(); err != nil {
		var zero T
		return zero, err
	}
	return fn()
}
