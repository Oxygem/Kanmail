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

func RefreshDefaultMailApp(ctx context.Context) {}

func OpenDefaultAppsSettings() error {
	return errors.New("default apps settings are only available on Windows")
}
