//go:build !darwin || !cgo

package util

import "errors"

func DefaultMailAppSupported() bool {
	return false
}

func IsDefaultMailApp() bool {
	return false
}

func SetDefaultMailApp() error {
	return errors.New("setting the default mail app is not supported on this platform")
}
