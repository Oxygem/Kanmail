package util

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestCachedKeyringExplainsErrors(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("Secret Service platforms only")
	}

	cause := errors.New("failed to unlock correct collection")
	keyring.MockInitWithError(cause)
	t.Cleanup(keyring.MockInit)

	k := NewCachedKeyring()
	_, getErr := k.Get("service", "user")
	for name, err := range map[string]error{
		"get":    getErr,
		"set":    k.Set("service", "user", "value"),
		"delete": k.Delete("service", "user"),
	} {
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "system keyring") {
			t.Errorf("%s: unexpected error: %v", name, err)
		}
	}
}
