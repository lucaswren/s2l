//go:build !linux

package network

import (
	"context"
	"fmt"
	"time"
)

func WaitInterface(name string, timeout time.Duration) error {
	return WaitInterfaceContext(context.Background(), name, timeout)
}

func WaitInterfaceContext(ctx context.Context, name string, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("WaitInterface is only supported on linux")
}

func InterfacePresent(string) (bool, error) {
	return false, fmt.Errorf("interface inspection requires Linux")
}
