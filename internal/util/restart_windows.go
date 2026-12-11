//go:build windows

package util

import (
	"os"
	"strconv"

	"golang.org/x/sys/windows"
)

const restartWaitMS = 10000

// Waits for the Kanmail being replaced to exit, as it still holds the single
// instance lock and this one would otherwise hand over to it and quit
func WaitForRestartingParent() {
	pid, err := strconv.Atoi(os.Getenv(RestartingParentPIDEnv))
	os.Unsetenv(RestartingParentPIDEnv)
	if err != nil {
		return
	}

	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(handle)
	_, _ = windows.WaitForSingleObject(handle, restartWaitMS)
}
