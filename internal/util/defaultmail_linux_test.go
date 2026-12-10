//go:build linux

package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDesktopExecQuote(t *testing.T) {
	assert.Equal(t, `"/home/me/Kanmail.AppImage"`, desktopExecQuote("/home/me/Kanmail.AppImage"))
	assert.Equal(t, `"/home/me/My Apps/Kanmail.AppImage"`, desktopExecQuote("/home/me/My Apps/Kanmail.AppImage"))
	assert.Equal(t, `"/a\\$b\\"c\\\\d%%e"`, desktopExecQuote(`/a$b"c\d%e`))
}

func TestMailtoDesktopEntry(t *testing.T) {
	assert.Equal(t, "[Desktop Entry]\n"+
		"Type=Application\n"+
		"Name=Kanmail\n"+
		"Exec=\"/opt/Kanmail.AppImage\" %u\n"+
		"NoDisplay=true\n"+
		"MimeType=x-scheme-handler/mailto;\n",
		mailtoDesktopEntry("/opt/Kanmail.AppImage"))
}
