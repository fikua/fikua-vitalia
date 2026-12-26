package enrollment

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/fikua/fikua-vitalia/internal/directory"
)

func TestFailureReason_HasNoPersonalData(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{&DirectoryError{Err: &directory.APIError{Status: 503, Path: "/users", Body: "user 282812345"}}, "directory: HTTP 503"},
		{&DirectoryError{Err: fmt.Errorf("get ?username=282812345: %w", context.DeadlineExceeded)}, "directory: timeout"},
		{&DirectoryError{Err: errors.New("get ?username=282812345: refused")}, "directory: unavailable"},
		{errors.New("begin: connection lost"), "begin: connection lost"},
	}
	for _, tt := range tests {
		if got := failureReason(tt.err); got != tt.want {
			t.Errorf("reason = %q, want %q", got, tt.want)
		}
	}
}
