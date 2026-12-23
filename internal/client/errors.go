package client

import "errors"

// ExitError represents a command failure with a specific process exit code.
// When Msg is empty, main() exits silently with Code without printing an extra line.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string {
	return e.Msg
}

// ExitCode extracts the exit code for err (0 for nil, e.Code for *ExitError, 1 otherwise).
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		return exitErr.Code
	}
	return 1
}
