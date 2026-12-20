//go:build linux

package network

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCancelMissingInterfaceWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := WaitInterfaceContext(ctx, "missing-s2l-fixture", time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
