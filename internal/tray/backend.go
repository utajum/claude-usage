package tray

import (
	"fyne.io/systray"
)

// backend is the system tray implementation in use. The default is
// fyne.io/systray (StatusNotifierItem over D-Bus on Linux, native APIs on
// Windows and macOS). On X11 desktops without a StatusNotifierItem host
// (awesome, Openbox + tint2/stalonetray, i3bar, older XFCE panels, ...) an
// XEmbed backend is used instead, see selectBackend.
type backend interface {
	Run(onReady, onExit func())
	Quit()
	SetIcon(iconBytes []byte)
	SetTitle(title string)
	SetTooltip(text string)
	AddMenuItem(title, tooltip string) menuItem
	AddSeparator()
}

// menuItem is a single entry of the tray menu.
type menuItem interface {
	SetTitle(title string)
	SetTooltip(tooltip string)
	Enable()
	Disable()
	Show()
	Hide()
	// Clicked returns the channel that receives a value each time the item
	// is activated.
	Clicked() <-chan struct{}
}

// fyneBackend wraps fyne.io/systray.
type fyneBackend struct{}

func (fyneBackend) Run(onReady, onExit func()) { systray.Run(onReady, onExit) }
func (fyneBackend) Quit()                      { systray.Quit() }
func (fyneBackend) SetIcon(iconBytes []byte)   { systray.SetIcon(iconBytes) }
func (fyneBackend) SetTitle(title string)      { systray.SetTitle(title) }
func (fyneBackend) SetTooltip(text string)     { systray.SetTooltip(text) }
func (fyneBackend) AddSeparator()              { systray.AddSeparator() }

func (fyneBackend) AddMenuItem(title, tooltip string) menuItem {
	return fyneMenuItem{systray.AddMenuItem(title, tooltip)}
}

type fyneMenuItem struct{ *systray.MenuItem }

func (m fyneMenuItem) Clicked() <-chan struct{} { return m.ClickedCh }
