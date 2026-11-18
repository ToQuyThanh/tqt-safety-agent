// Package taskerr is the error type for invalid task requests: reported as HTTP 400
// by the server and as "error: ..." (exit 1) by the CLI, never as a crash.
package taskerr

import (
	"errors"
	"fmt"
)

// Error is an invalid request (bad option, unknown task, malformed input).
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

// New formats a task error.
func New(format string, args ...any) error { return &Error{msg: fmt.Sprintf(format, args...)} }

// Is reports whether err (or anything it wraps) is a task error.
func Is(err error) bool {
	var e *Error
	return errors.As(err, &e)
}
