//go:build darwin && cgo

package util

/*
#cgo CFLAGS: -Wno-deprecated-declarations
#cgo LDFLAGS: -framework CoreServices -framework CoreFoundation
#include <CoreServices/CoreServices.h>

static CFStringRef mailtoScheme(void) {
	return CFSTR("mailto");
}

// 1 = default, 0 = not default, -1 = not running from an app bundle
static int isDefaultMailApp(void) {
	CFStringRef bundleID = CFBundleGetIdentifier(CFBundleGetMainBundle());
	if (bundleID == NULL) {
		return -1;
	}
	CFStringRef handler = LSCopyDefaultHandlerForURLScheme(mailtoScheme());
	if (handler == NULL) {
		return 0;
	}
	int isDefault = CFStringCompare(handler, bundleID, kCFCompareCaseInsensitive) == kCFCompareEqualTo;
	CFRelease(handler);
	return isDefault;
}

static OSStatus setDefaultMailApp(void) {
	CFStringRef bundleID = CFBundleGetIdentifier(CFBundleGetMainBundle());
	if (bundleID == NULL) {
		return -1;
	}
	return LSSetDefaultHandlerForURLScheme(mailtoScheme(), bundleID);
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
)

func DefaultMailAppSupported() bool {
	return C.isDefaultMailApp() >= 0
}

func IsDefaultMailApp() bool {
	return C.isDefaultMailApp() == 1
}

// On macOS 12+ the system asks the user to confirm the change, so this returns
// before it takes effect
func SetDefaultMailApp() error {
	if status := C.setDefaultMailApp(); status != 0 {
		return fmt.Errorf("failed to set default mail app: OSStatus %d", status)
	}
	return nil
}

func RefreshDefaultMailApp(ctx context.Context) {}

func OpenDefaultAppsSettings() error {
	return errors.New("default apps settings are only available on Windows")
}
