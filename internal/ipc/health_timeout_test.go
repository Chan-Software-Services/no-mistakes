package ipc

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestHealthTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"":      10 * time.Second,
		"2s":    2 * time.Second,
		"later": 10 * time.Second,
		"-1s":   10 * time.Second,
	} {
		t.Setenv("NM_TEST_DAEMON_HEALTH_TIMEOUT", value)
		if got := HealthTimeout(); got != want {
			t.Errorf("HealthTimeout() with %q = %v, want %v", value, got, want)
		}
	}
}

func TestIsUnanswered(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"a reply that ran out of time", fmt.Errorf("read response: %w", &CallTimeoutError{Method: MethodHealth}), true},
		{"a connection that ran out of time", fmt.Errorf("dial ipc: %w", &ConnectTimeoutError{}), true},
		{"a refused connection", errors.New("connection refused"), false},
	} {
		if got := IsUnanswered(tc.err); got != tc.want {
			t.Errorf("IsUnanswered(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
