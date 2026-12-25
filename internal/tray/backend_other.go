//go:build !(linux || freebsd || openbsd || netbsd)

package tray

// selectBackend returns the native fyne.io/systray backend on Windows and macOS.
func selectBackend() backend {
	return fyneBackend{}
}
