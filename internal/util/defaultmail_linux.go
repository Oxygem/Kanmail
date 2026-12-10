//go:build linux

package util

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog"
)

const mailtoMimeType = "x-scheme-handler/mailto"

// Registered by Kanmail itself (rather than at install time), as an AppImage
// has nothing installed and can be moved around
const mailtoDesktopID = "com.oxygem.kanmail.desktop"

func mailtoDesktopFile() (string, error) {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "applications", mailtoDesktopID), nil
}

// Quoted per the desktop entry spec: escape the reserved characters inside
// quotes, then double every backslash again for string value escaping
func desktopExecQuote(arg string) string {
	var quoted strings.Builder
	for _, r := range arg {
		switch r {
		case '"', '`', '$', '\\':
			quoted.WriteRune('\\')
		}
		quoted.WriteRune(r)
	}
	escaped := strings.ReplaceAll(quoted.String(), `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, "%", "%%")
	return `"` + escaped + `"`
}

func mailtoDesktopEntry(appImage string) string {
	return "[Desktop Entry]\n" +
		"Type=Application\n" +
		"Name=Kanmail\n" +
		"Exec=" + desktopExecQuote(appImage) + " %u\n" +
		"NoDisplay=true\n" +
		"MimeType=" + mailtoMimeType + ";\n"
}

func DefaultMailAppSupported() bool {
	if os.Getenv("APPIMAGE") == "" {
		return false
	}
	_, err := exec.LookPath("xdg-mime")
	return err == nil
}

func IsDefaultMailApp() bool {
	out, err := exec.Command("xdg-mime", "query", "default", mailtoMimeType).Output()
	return err == nil && strings.TrimSpace(string(out)) == mailtoDesktopID
}

func writeMailtoDesktopFile() error {
	appImage := os.Getenv("APPIMAGE")
	if appImage == "" {
		return errors.New("not running from an AppImage")
	}

	filename, err := mailtoDesktopFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filename, []byte(mailtoDesktopEntry(appImage)), 0o644); err != nil {
		return err
	}

	// Not installed everywhere and only refreshes the MIME cache, so failures are fine
	_ = exec.Command("update-desktop-database", filepath.Dir(filename)).Run()
	return nil
}

func SetDefaultMailApp() error {
	if err := writeMailtoDesktopFile(); err != nil {
		return fmt.Errorf("failed to write desktop file: %w", err)
	}
	if out, err := exec.Command("xdg-mime", "default", mailtoDesktopID, mailtoMimeType).CombinedOutput(); err != nil {
		return fmt.Errorf("failed to set default mail app: %w: %s", err, out)
	}
	return nil
}

// Keeps the registered AppImage path current if Kanmail has been moved or updated
func RefreshDefaultMailApp(ctx context.Context) {
	filename, err := mailtoDesktopFile()
	if err != nil {
		return
	}
	existing, err := os.ReadFile(filename)
	if err != nil || os.Getenv("APPIMAGE") == "" || string(existing) == mailtoDesktopEntry(os.Getenv("APPIMAGE")) {
		return
	}
	if err := writeMailtoDesktopFile(); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to refresh mailto desktop file")
	}
}

func OpenDefaultAppsSettings() error {
	return errors.New("default apps settings are only available on Windows")
}
