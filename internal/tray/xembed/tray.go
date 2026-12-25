//go:build linux || freebsd || openbsd || netbsd

// Package xembed implements a system tray icon using the freedesktop.org
// System Tray protocol (XEmbed). It is used on X11 desktops that have no
// StatusNotifierItem host: awesome, Openbox/Fluxbox/IceWM with tint2 or
// stalonetray, i3bar, dwm systray patches, older XFCE panels, etc.
//
// It is pure Go (no cgo): the icon, tooltip and popup menu are rendered
// client side and uploaded with core X11 requests.
package xembed

import (
	"bytes"
	"image"
	"image/draw"
	"image/png"
	"log"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	xdraw "golang.org/x/image/draw"
)

const (
	defaultIconSize = 22
	tooltipDelay    = 500 * time.Millisecond
	windowTitle     = "Claude Usage"
)

// Tray is an XEmbed system tray icon with a tooltip and a popup menu.
type Tray struct {
	// mu protects the fields below that are set from other goroutines
	// (icon, tooltip, menu items).
	mu      sync.Mutex
	icon    image.Image
	tooltip string
	items   []*MenuItem

	wake     chan struct{}
	quit     chan struct{}
	quitOnce sync.Once
	done     chan struct{}

	// Fields below are only used by the event loop goroutine.
	conn    *xgb.Conn
	screen  *xproto.ScreenInfo
	atoms   *atoms
	pf      pixelFormat
	dpi     float64
	mono    *textStyle
	prop    *textStyle
	keys    map[xproto.Keycode]xproto.Keysym
	manager xproto.Window // tray manager (selection owner), 0 if none

	win      xproto.Window // our icon window, 0 if not docked
	winGC    xproto.Gcontext
	depth    byte
	argb     bool
	colormap xproto.Colormap
	width    int
	height   int
	mapped   bool

	hovering  bool
	tipTimer  *time.Timer
	tipC      <-chan time.Time
	tip       *popup
	tipShown  string
	menu      *menuPopup
	lastPress time.Time
}

// New creates a tray icon. Call Run to show it.
func New() *Tray {
	return &Tray{
		wake: make(chan struct{}, 1),
		quit: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// SetIcon sets the icon from PNG bytes.
func (t *Tray) SetIcon(iconBytes []byte) {
	img, err := png.Decode(bytes.NewReader(iconBytes))
	if err != nil {
		log.Printf("xembed: invalid icon: %v", err)
		return
	}
	t.mu.Lock()
	t.icon = img
	t.mu.Unlock()
	t.poke()
}

// SetTitle is a no-op: XEmbed tray icons have no title text.
func (t *Tray) SetTitle(string) {}

// SetTooltip sets the text shown when hovering the icon. Lines are separated by '\n'.
func (t *Tray) SetTooltip(text string) {
	t.mu.Lock()
	t.tooltip = text
	t.mu.Unlock()
	t.poke()
}

// Quit removes the icon and makes Run return.
func (t *Tray) Quit() {
	t.quitOnce.Do(func() { close(t.quit) })
}

func (t *Tray) poke() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// Run connects to the X server, docks the icon and processes events until
// Quit is called. onReady is called (in its own goroutine) once the
// connection is set up; onExit is called before Run returns.
func (t *Tray) Run(onReady, onExit func()) {
	if err := t.setup(); err != nil {
		log.Fatalf("xembed: cannot start X11 system tray icon: %v", err)
	}
	if onReady != nil {
		go onReady()
	}

	events := make(chan xgb.Event, 64)
	go func() {
		defer close(events)
		for {
			ev, err := t.conn.WaitForEvent()
			if ev == nil && err == nil {
				return // connection closed
			}
			if err != nil {
				// Asynchronous errors from unchecked requests (e.g. a window
				// that disappeared under us) are expected occasionally.
				continue
			}
			events <- ev
		}
	}()

loop:
	for {
		select {
		case <-t.quit:
			break loop
		case ev, ok := <-events:
			if !ok {
				log.Println("xembed: X connection closed")
				break loop
			}
			t.handleEvent(ev)
		case <-t.wake:
			t.refresh()
		case <-t.tipC:
			t.tipC = nil
			if t.hovering && t.menu == nil {
				t.showTooltip()
			}
		}
	}

	t.closeMenu()
	t.hideTooltip()
	t.undock()
	t.conn.Close()
	if onExit != nil {
		onExit()
	}
	close(t.done)
}

func (t *Tray) setup() error {
	c, err := xgb.NewConn()
	if err != nil {
		return err
	}
	t.conn = c
	t.screen = xproto.Setup(c).DefaultScreen(c)

	if t.atoms, err = internAtoms(c, c.DefaultScreen); err != nil {
		return err
	}
	if t.pf, err = newPixelFormat(c); err != nil {
		return err
	}
	t.dpi = screenDPI(c, t.screen.Root)
	if t.mono, err = newMonoStyle(10, t.dpi); err != nil {
		return err
	}
	if t.prop, err = newPropStyle(10, t.dpi); err != nil {
		return err
	}
	t.keys = keycodesFor(c, keyEscape, keyUp, keyDown, keyReturn, keyKPEnter)

	// Listen on the root window for MANAGER client messages, which announce
	// a (new) tray, e.g. when the window manager restarts.
	xproto.ChangeWindowAttributes(c, t.screen.Root, xproto.CwEventMask,
		[]uint32{xproto.EventMaskStructureNotify})

	t.dock()
	return nil
}

// dock embeds a new icon window into the current tray, if there is one.
func (t *Tray) dock() {
	r, err := xproto.GetSelectionOwner(t.conn, t.atoms.trayS).Reply()
	if err != nil || r.Owner == xproto.WindowNone {
		log.Println("xembed: no system tray running, waiting for one to appear")
		return
	}
	t.undock()
	t.manager = r.Owner

	// Get notified when the tray goes away.
	xproto.ChangeWindowAttributes(t.conn, t.manager, xproto.CwEventMask,
		[]uint32{xproto.EventMaskStructureNotify})

	if err := t.createIconWindow(); err != nil {
		log.Printf("xembed: cannot create icon window: %v", err)
		t.manager = 0
		return
	}

	data := xproto.ClientMessageDataUnionData32New([]uint32{
		uint32(xproto.TimeCurrentTime), sysTrayRequestDock, uint32(t.win), 0, 0,
	})
	ev := xproto.ClientMessageEvent{Format: 32, Window: t.manager, Type: t.atoms.trayOpcode, Data: data}
	xproto.SendEvent(t.conn, false, t.manager, xproto.EventMaskNoEvent, string(ev.Bytes()))
	log.Printf("xembed: docked into system tray (window 0x%x, argb=%v)", t.manager, t.argb)
}

// trayVisual returns the visual advertised by the tray, if it is a 32-bit
// ARGB visual.
func (t *Tray) trayVisual() (xproto.Visualid, bool) {
	r, err := xproto.GetProperty(t.conn, false, t.manager, t.atoms.trayVisual,
		xproto.AtomVisualid, 0, 1).Reply()
	if err != nil || r.Format != 32 || len(r.Value) < 4 {
		return 0, false
	}
	vid := xproto.Visualid(xgb.Get32(r.Value))
	for _, d := range t.screen.AllowedDepths {
		if d.Depth != 32 {
			continue
		}
		for _, v := range d.Visuals {
			if v.VisualId == vid {
				return vid, true
			}
		}
	}
	return 0, false
}

func (t *Tray) createIconWindow() error {
	c := t.conn
	win, err := xproto.NewWindowId(c)
	if err != nil {
		return err
	}
	events := uint32(xproto.EventMaskExposure | xproto.EventMaskStructureNotify |
		xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease |
		xproto.EventMaskEnterWindow | xproto.EventMaskLeaveWindow)

	t.width, t.height = defaultIconSize, defaultIconSize
	t.mapped = false
	t.argb = false
	t.colormap = 0
	visual, argb := t.trayVisual()

	if argb {
		// The tray composites 32-bit icons: draw with real transparency.
		cmap, err := xproto.NewColormapId(c)
		if err != nil {
			return err
		}
		if err := xproto.CreateColormapChecked(c, xproto.ColormapAllocNone, cmap, t.screen.Root, visual).Check(); err != nil {
			return err
		}
		err = xproto.CreateWindowChecked(c, 32, win, t.screen.Root, 0, 0,
			uint16(t.width), uint16(t.height), 0, xproto.WindowClassInputOutput, visual,
			xproto.CwBackPixel|xproto.CwBorderPixel|xproto.CwEventMask|xproto.CwColormap,
			[]uint32{0, 0, events, uint32(cmap)}).Check()
		if err != nil {
			xproto.FreeColormap(c, cmap)
			return err
		}
		t.depth, t.argb, t.colormap = 32, true, cmap
	} else {
		// Classic tray: inherit the parent background and blend the icon
		// onto it ourselves.
		err = xproto.CreateWindowChecked(c, t.screen.RootDepth, win, t.screen.Root, 0, 0,
			uint16(t.width), uint16(t.height), 0, xproto.WindowClassInputOutput, t.screen.RootVisual,
			xproto.CwBackPixmap|xproto.CwEventMask,
			[]uint32{xproto.BackPixmapParentRelative, events}).Check()
		if err != nil {
			return err
		}
		t.depth = t.screen.RootDepth
	}
	t.win = win

	gc, err := xproto.NewGcontextId(c)
	if err != nil {
		return err
	}
	xproto.CreateGC(c, gc, xproto.Drawable(win), 0, nil)
	t.winGC = gc

	setWindowNames(c, t.atoms, win, windowTitle)
	setUint32Prop(c, win, t.atoms.xembedInfo, t.atoms.xembedInfo, xembedVersion, xembedMapped)
	return nil
}

// undock destroys the icon window (if any).
func (t *Tray) undock() {
	t.closeMenu()
	t.hideTooltip()
	if t.win != 0 {
		xproto.FreeGC(t.conn, t.winGC)
		xproto.DestroyWindow(t.conn, t.win)
		t.win = 0
	}
	if t.colormap != 0 {
		xproto.FreeColormap(t.conn, t.colormap)
		t.colormap = 0
	}
	t.manager = 0
	t.mapped = false
	t.hovering = false
}

func (t *Tray) handleEvent(ev xgb.Event) {
	switch e := ev.(type) {
	case xproto.ExposeEvent:
		if e.Count != 0 {
			return
		}
		switch {
		case e.Window == t.win:
			t.drawIcon()
		case t.tip != nil && e.Window == t.tip.win:
			t.tip.present()
		case t.menu != nil && e.Window == t.menu.win:
			t.menu.present()
		}

	case xproto.ConfigureNotifyEvent:
		if e.Window == t.win && (int(e.Width) != t.width || int(e.Height) != t.height) {
			t.width, t.height = int(e.Width), int(e.Height)
			t.drawIcon()
		}

	case xproto.MapNotifyEvent:
		if e.Window == t.win {
			t.mapped = true
			t.drawIcon()
		}

	case xproto.UnmapNotifyEvent:
		if e.Window == t.win {
			t.mapped = false
		}

	case xproto.DestroyNotifyEvent:
		switch {
		case t.manager != 0 && e.Window == t.manager:
			log.Println("xembed: system tray went away, waiting for it to come back")
			t.undock()
		case t.win != 0 && e.Window == t.win:
			// The tray destroyed our window: re-dock if it is still there.
			t.win = 0
			t.undock()
			t.dock()
		}

	case xproto.ClientMessageEvent:
		if e.Window == t.screen.Root && e.Type == t.atoms.manager &&
			xproto.Atom(e.Data.Data32[1]) == t.atoms.trayS {
			log.Println("xembed: new system tray detected")
			t.dock()
		}

	case xproto.EnterNotifyEvent:
		if e.Event == t.win && e.Mode == xproto.NotifyModeNormal {
			t.hovering = true
			if t.tip == nil && t.menu == nil {
				t.startTooltipTimer()
			}
		}

	case xproto.LeaveNotifyEvent:
		if e.Event == t.win && e.Mode == xproto.NotifyModeNormal {
			t.hovering = false
			t.stopTooltipTimer()
			t.hideTooltip()
		}

	case xproto.ButtonPressEvent:
		if t.menu != nil {
			t.menu.buttonPress(e)
			return
		}
		if e.Event == t.win && e.Detail >= 1 && e.Detail <= 3 {
			t.stopTooltipTimer()
			t.hideTooltip()
			t.openMenu(int(e.RootX), int(e.RootY))
		}

	case xproto.ButtonReleaseEvent:
		if t.menu != nil {
			t.menu.buttonRelease(e)
		}

	case xproto.MotionNotifyEvent:
		if t.menu != nil {
			t.menu.motion(e)
		}

	case xproto.KeyPressEvent:
		if t.menu != nil {
			t.menu.key(t.keys[e.Detail])
		}
	}
}

// refresh redraws whatever depends on state changed by other goroutines.
func (t *Tray) refresh() {
	t.drawIcon()
	if t.tip != nil {
		t.mu.Lock()
		text := t.tooltip
		t.mu.Unlock()
		if text != t.tipShown {
			t.showTooltip()
		}
	}
	if t.menu != nil {
		t.menu.rebuild()
	}
}

func (t *Tray) drawIcon() {
	if t.win == 0 || !t.mapped || t.width <= 0 || t.height <= 0 {
		return
	}
	t.mu.Lock()
	icon := t.icon
	t.mu.Unlock()

	var canvas *image.RGBA
	if !t.argb {
		// Paint the inherited background, then read it back to blend onto.
		xproto.ClearArea(t.conn, false, t.win, 0, 0, 0, 0)
		bg, err := t.pf.getImage(t.conn, xproto.Drawable(t.win), t.width, t.height)
		if err == nil {
			canvas = bg
		}
	}
	if canvas == nil {
		canvas = image.NewRGBA(image.Rect(0, 0, t.width, t.height))
	}

	if icon != nil {
		size := min(t.width, t.height)
		x := (t.width - size) / 2
		y := (t.height - size) / 2
		dst := image.Rect(x, y, x+size, y+size)
		if icon.Bounds().Dx() == size && icon.Bounds().Dy() == size {
			draw.Draw(canvas, dst, icon, icon.Bounds().Min, draw.Over)
		} else {
			xdraw.CatmullRom.Scale(canvas, dst, icon, icon.Bounds(), xdraw.Over, nil)
		}
	}
	t.pf.putImage(t.conn, xproto.Drawable(t.win), t.winGC, t.depth, canvas)
}

func (t *Tray) startTooltipTimer() {
	t.stopTooltipTimer()
	t.tipTimer = time.NewTimer(tooltipDelay)
	t.tipC = t.tipTimer.C
}

func (t *Tray) stopTooltipTimer() {
	if t.tipTimer != nil {
		t.tipTimer.Stop()
		t.tipTimer = nil
	}
	t.tipC = nil
}

// iconRootRect returns the icon window's geometry in root coordinates.
func (t *Tray) iconRootRect() image.Rectangle {
	r, err := xproto.TranslateCoordinates(t.conn, t.win, t.screen.Root, 0, 0).Reply()
	if err != nil {
		return image.Rect(0, 0, t.width, t.height)
	}
	return image.Rect(int(r.DstX), int(r.DstY), int(r.DstX)+t.width, int(r.DstY)+t.height)
}

// placeNear returns the position of a w×h popup next to anchor (the icon),
// below it when the icon is in the upper half of the screen, above otherwise,
// kept inside the screen.
func (t *Tray) placeNear(anchor image.Rectangle, w, h int) (int, int) {
	sw, sh := int(t.screen.WidthInPixels), int(t.screen.HeightInPixels)
	gap := 2
	x := anchor.Min.X + anchor.Dx()/2 - w/2
	var y int
	if anchor.Min.Y+anchor.Dy()/2 < sh/2 {
		y = anchor.Max.Y + gap
	} else {
		y = anchor.Min.Y - h - gap
	}
	x = max(0, min(x, sw-w))
	y = max(0, min(y, sh-h))
	return x, y
}
