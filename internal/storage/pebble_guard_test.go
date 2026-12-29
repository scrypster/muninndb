package storage

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble"
)

func TestIsClosedPanic(t *testing.T) {
	tests := []struct {
		name string
		val  any
		want bool
	}{
		// Error path — pebble.ErrClosed directly.
		{"ErrClosed direct", pebble.ErrClosed, true},
		// Error path — wrapped pebble.ErrClosed.
		{"ErrClosed wrapped", fmt.Errorf("wrapped: %w", pebble.ErrClosed), true},
		// String path — applyInternal formatted message.
		{"applyInternal string", "pebble: closed", true},
		// String path — record package LogWriter teardown (the flaky-test variant).
		{"record closed LogWriter", "pebble/record: closed LogWriter", true},
		// String path — partial match within longer message.
		{"pebble/record prefix only", "pebble/record: closed", true},
		// Error path — record package LogWriter teardown as an error value.
		{"record closed LogWriter error", errors.New("pebble/record: closed LogWriter"), true},
		// Unrelated error — must not be swallowed.
		{"unrelated error", errors.New("some other error"), false},
		// Unrelated string — must not be swallowed.
		{"unrelated string", "index out of range", false},
		// Nil — must not be swallowed.
		{"nil", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsClosedPanic(tt.val)
			if got != tt.want {
				t.Errorf("isClosedPanic(%v) = %v, want %v", tt.val, got, tt.want)
			}
		})
	}
}
