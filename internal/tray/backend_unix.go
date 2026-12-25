//go:build linux || freebsd || openbsd || netbsd

package tray

import (
	"log"
	"os"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"

	"claude-usage/internal/tray/xembed"
)

// TrayBackendEnv selects the tray protocol on Linux/BSD:
//
//	auto   (default) StatusNotifierItem if a host is running, otherwise XEmbed
//	sni    always use StatusNotifierItem (KDE, GNOME + AppIndicator, XFCE, ...)
//	xembed always use the legacy XEmbed system tray (awesome, Openbox, i3, ...)
const TrayBackendEnv = "CLAUDE_USAGE_TRAY"

// detectTimeout is how long auto-detection waits for a tray to show up. When
// the app is autostarted at login it may start before the panel/tray does.
const detectTimeout = 10 * time.Second

// selectBackend picks the tray protocol for the current desktop.
func selectBackend() backend {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(TrayBackendEnv)))
	switch mode {
	case "sni", "statusnotifier", "appindicator":
		log.Printf("Tray backend: StatusNotifierItem (forced by %s)", TrayBackendEnv)
		return fyneBackend{}
	case "xembed", "x11", "legacy":
		log.Printf("Tray backend: XEmbed (forced by %s)", TrayBackendEnv)
		return xembedBackend{xembed.New()}
	case "", "auto":
	default:
		log.Printf("Unknown %s=%q, falling back to auto-detection", TrayBackendEnv, mode)
	}

	deadline := time.Now().Add(detectTimeout)
	for {
		if snHostAvailable() {
			log.Println("Tray backend: StatusNotifierItem (D-Bus watcher found)")
			return fyneBackend{}
		}
		if xembed.Available() {
			log.Println("Tray backend: XEmbed (no StatusNotifierItem watcher, X11 system tray found)")
			return xembedBackend{xembed.New()}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Nothing found yet. The StatusNotifierItem backend re-registers itself
	// as soon as a watcher appears, so it is the better bet for a desktop
	// whose panel is still starting (or GNOME without the AppIndicator
	// extension, where installing the extension makes the icon appear).
	log.Printf("Tray backend: no system tray detected yet, using StatusNotifierItem "+
		"(set %s=xembed to force the X11 system tray)", TrayBackendEnv)
	return fyneBackend{}
}

// snHostAvailable reports whether a StatusNotifierWatcher is registered on
// the session bus, i.e. whether a StatusNotifierItem icon would be shown.
func snHostAvailable() bool {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return false
	}
	defer conn.Close()

	var hasOwner bool
	err = conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0,
		"org.kde.StatusNotifierWatcher").Store(&hasOwner)
	return err == nil && hasOwner
}

// xembedBackend adapts xembed.Tray to the backend interface.
type xembedBackend struct{ *xembed.Tray }

func (b xembedBackend) AddMenuItem(title, tooltip string) menuItem {
	return b.Tray.AddMenuItem(title, tooltip)
}
