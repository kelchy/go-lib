package convex

import "fmt"

// Error is a Convex function error or an HTTP failure from the deployment.
// Data holds the decoded ConvexError data when the function threw one.
type Error struct {
	Message    string
	Data       interface{}
	StatusCode int
}

func (err *Error) Error() string {
	if err.StatusCode != 0 && err.StatusCode != 560 {
		return fmt.Sprintf("convex: %s (HTTP %d)", err.Message, err.StatusCode)
	}
	return "convex: " + err.Message
}
