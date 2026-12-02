package errs

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestCodeOf(t *testing.T) {
	base := New(DeadlockDetected, "deadlock detected")
	wrapped := fmt.Errorf("update: %w", base)
	if CodeOf(wrapped) != DeadlockDetected || !errors.Is(wrapped, base) || !IsRetryable(wrapped) {
		t.Fatal("wrapped code lost")
	}
	inner := Wrap(SerializationFailure, errors.New("cause"), "could not serialize access due to %s", "concurrent update")
	if inner.Error() != "could not serialize access due to concurrent update: cause" {
		t.Fatal(inner.Error())
	}
	if !Is(inner, SerializationFailure) || Is(nil, SerializationFailure) {
		t.Fatal("Is")
	}
	if CodeOf(nil) != "" || CodeOf(errors.New("x")) != InternalError {
		t.Fatal("default codes")
	}
	if CodeOf(fmt.Errorf("x: %w", context.Canceled)) != QueryCanceled {
		t.Fatal("context")
	}
	// The outermost coded error wins.
	if CodeOf(Wrap(InFailedSQLTransaction, base, "x")) != InFailedSQLTransaction {
		t.Fatal("outermost")
	}
}
