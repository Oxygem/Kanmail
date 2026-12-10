//go:build windows

package util

import (
	"context"
	"fmt"
	"os"

	"github.com/rs/zerolog"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	mailtoProgID             = "Kanmail.mailto"
	registeredAppName        = "Kanmail"
	capabilitiesKey          = `Software\Kanmail\Capabilities`
	mailtoUserChoiceKey      = `Software\Microsoft\Windows\Shell\Associations\UrlAssociations\mailto\UserChoice`
	defaultAppsSettingsLink  = "ms-settings:defaultapps?registeredAppUser=" + registeredAppName
	registeredApplicationKey = `Software\RegisteredApplications`
)

func DefaultMailAppSupported() bool {
	return true
}

func IsDefaultMailApp() bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, mailtoUserChoiceKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()

	progID, _, err := key.GetStringValue("ProgId")
	return err == nil && progID == mailtoProgID
}

// Windows doesn't let apps make themselves the default, so this registers
// Kanmail as an option and opens Settings for the user to pick it
func DefaultMailAppOpensSettings() bool {
	return true
}

func setRegistryStrings(path string, values map[string]string) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()

	for name, value := range values {
		if err := key.SetStringValue(name, value); err != nil {
			return err
		}
	}
	return nil
}

func registerMailApp() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	progIDKey := `Software\Classes\` + mailtoProgID
	keys := []struct {
		path   string
		values map[string]string
	}{
		{progIDKey, map[string]string{"": "Kanmail email link", "URL Protocol": ""}},
		{progIDKey + `\DefaultIcon`, map[string]string{"": exe + ",0"}},
		{progIDKey + `\shell\open\command`, map[string]string{"": `"` + exe + `" "%1"`}},
		{capabilitiesKey, map[string]string{
			"ApplicationName":        "Kanmail",
			"ApplicationDescription": "The email client that works like a kanban board",
		}},
		{capabilitiesKey + `\URLAssociations`, map[string]string{"mailto": mailtoProgID}},
		{registeredApplicationKey, map[string]string{registeredAppName: capabilitiesKey}},
	}
	for _, k := range keys {
		if err := setRegistryStrings(k.path, k.values); err != nil {
			return fmt.Errorf("failed to write registry key %s: %w", k.path, err)
		}
	}
	return nil
}

func SetDefaultMailApp() error {
	if err := registerMailApp(); err != nil {
		return err
	}

	verb, _ := windows.UTF16PtrFromString("open")
	link, _ := windows.UTF16PtrFromString(defaultAppsSettingsLink)
	if err := windows.ShellExecute(0, verb, link, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return fmt.Errorf("failed to open default apps settings: %w", err)
	}
	return nil
}

// Keeps the registered exe path current if Kanmail has been moved or updated
func RefreshDefaultMailApp(ctx context.Context) {
	key, err := registry.OpenKey(registry.CURRENT_USER, registeredApplicationKey, registry.QUERY_VALUE)
	if err != nil {
		return
	}
	_, _, err = key.GetStringValue(registeredAppName)
	key.Close()
	if err != nil {
		return
	}
	if err := registerMailApp(); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to refresh mail app registration")
	}
}
