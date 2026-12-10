//go:build (darwin && !cgo) || (!darwin && !linux && !windows)

package util

import (
	"context"
	"errors"
)

func DefaultMailAppSupported() bool {
	return false
}

func IsDefaultMailApp() bool {
	return false
}

func SetDefaultMailApp() error {
	return errors.New("setting the default mail app is not supported on this platform")
}

func DefaultMailAppOpensSettings() bool {
	return false
}

func RefreshDefaultMailApp(ctx context.Context) {}
