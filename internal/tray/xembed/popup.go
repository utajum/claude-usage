//go:build linux || freebsd || openbsd || netbsd

package xembed

import (
	"image"
	"image/color"
	"image/draw"
	"log"
	"strings"
	"time"

	"github.com/jezek/xgb/xproto"
)

// Keysyms used for menu keyboard navigation.
const (
	keyEscape  xproto.Keysym = 0xff1b
	keyReturn  xproto.Keysym = 0xff0d
	keyKPEnter xproto.Keysym = 0xff8d
	keyUp      xproto.Keysym = 0xff52
	keyDown    xproto.Keysym = 0xff54
)

// Colours of the tooltip and the menu (dark theme).
var (
	colBg       = color.RGBA{0x23, 0x25, 0x2b, 0xff}
	colBorder   = color.RGBA{0x4b, 0x4f, 0x58, 0xff}
	colFg       = color.RGBA{0xe6, 0xe7, 0xea, 0xff}
	colDisabled = color.RGBA{0x8a, 0x8e, 0x96, 0xff}
	colHover    = color.RGBA{0x3d, 0x6f, 0xb6, 0xff}
	colHoverFg  = color.RGBA{0xff, 0xff, 0xff, 0xff}
	colSep      = color.RGBA{0x40, 0x43, 0x4b, 0xff}
)

// popup is an override-redirect window showing a client-side rendered image.
type popup struct {
	t     *Tray
	win   xproto.Window
	gc    xproto.Gcontext
	img   *image.RGBA
	x, y  int
	shown bool
}

func (t *Tray) newPopup(windowType xproto.Atom, events uint32) (*popup, error) {
	c := t.conn
	win, err := xproto.NewWindowId(c)
	if err != nil {
		return nil, err
	}
	bg := uint32(colBg.R)<<16 | uint32(colBg.G)<<8 | uint32(colBg.B)
	err = xproto.CreateWindowChecked(c, t.screen.RootDepth, win, t.screen.Root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOutput, t.screen.RootVisual,
		xproto.CwBackPixel|xproto.CwBorderPixel|xproto.CwOverrideRedirect|xproto.CwSaveUnder|xproto.CwEventMask,
		[]uint32{bg, 0, 1, 1, xproto.EventMaskExposure | events}).Check()
	if err != nil {
		return nil, err
	}
	gc, err := xproto.NewGcontextId(c)
	if err != nil {
		xproto.DestroyWindow(c, win)
		return nil, err
	}
	xproto.CreateGC(c, gc, xproto.Drawable(win), 0, nil)
	setWindowNames(c, t.atoms, win, windowTitle)
	setAtomProp(c, win, t.atoms.netWMWindowType, windowType)
	return &popup{t: t, win: win, gc: gc}, nil
}

// update moves/resizes the popup to show img at (x, y) and maps it.
func (p *popup) update(img *image.RGBA, x, y int) {
	c := p.t.conn
	b := img.Bounds()
	xproto.ConfigureWindow(c, p.win,
		xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth|xproto.ConfigWindowHeight|xproto.ConfigWindowStackMode,
		[]uint32{uint32(int32(x)), uint32(int32(y)), uint32(b.Dx()), uint32(b.Dy()), xproto.StackModeAbove})
	p.img, p.x, p.y = img, x, y
	if !p.shown {
		xproto.MapWindow(c, p.win)
		p.shown = true
	}
	p.present()
}

func (p *popup) present() {
	if p.img != nil && p.shown {
		p.t.pf.putImage(p.t.conn, xproto.Drawable(p.win), p.gc, p.t.screen.RootDepth, p.img)
	}
}

func (p *popup) destroy() {
	xproto.FreeGC(p.t.conn, p.gc)
	xproto.DestroyWindow(p.t.conn, p.win)
}

// newCanvas returns a w×h image with the popup background and a 1px border.
func newCanvas(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(colBorder), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(1, 1, w-1, h-1), image.NewUniform(colBg), image.Point{}, draw.Src)
	return img
}

func (t *Tray) scale(px int) int {
	return max(1, int(float64(px)*t.dpi/96+0.5))
}

// ---------------------------------------------------------------- tooltip

func (t *Tray) showTooltip() {
	t.mu.Lock()
	text := t.tooltip
	t.mu.Unlock()
	if text == "" || t.win == 0 {
		t.hideTooltip()
		return
	}

	lines := strings.Split(text, "\n")
	pad := t.scale(6)
	lineH := t.mono.height + t.scale(1)
	w := 0
	for _, l := range lines {
		w = max(w, t.mono.measure(l))
	}
	w += 2 * pad
	h := len(lines)*lineH + 2*pad - t.scale(1)

	img := newCanvas(w, h)
	for i, l := range lines {
		col := colFg
		if i == 0 {
			col = colHoverFg
		}
		t.mono.draw(img, pad, pad+i*lineH, l, col)
	}

	if t.tip == nil {
		p, err := t.newPopup(t.atoms.typeTooltip, 0)
		if err != nil {
			log.Printf("xembed: cannot create tooltip: %v", err)
			return
		}
		t.tip = p
	}
	x, y := t.placeNear(t.iconRootRect(), w, h)
	t.tip.update(img, x, y)
	t.tipShown = text
}

func (t *Tray) hideTooltip() {
	if t.tip != nil {
		t.tip.destroy()
		t.tip = nil
	}
	t.tipShown = ""
}

// ---------------------------------------------------------------- menu items

// MenuItem is an entry of the popup menu.
type MenuItem struct {
	t         *Tray
	title     string
	tooltip   string
	disabled  bool
	hidden    bool
	separator bool
	clicked   chan struct{}
}

// AddMenuItem appends an item to the menu.
func (t *Tray) AddMenuItem(title, tooltip string) *MenuItem {
	it := &MenuItem{t: t, title: title, tooltip: tooltip, clicked: make(chan struct{}, 1)}
	t.mu.Lock()
	t.items = append(t.items, it)
	t.mu.Unlock()
	t.poke()
	return it
}

// AddSeparator appends a separator line to the menu.
func (t *Tray) AddSeparator() {
	t.mu.Lock()
	t.items = append(t.items, &MenuItem{t: t, separator: true})
	t.mu.Unlock()
	t.poke()
}

func (m *MenuItem) set(fn func()) {
	m.t.mu.Lock()
	fn()
	m.t.mu.Unlock()
	m.t.poke()
}

// SetTitle changes the item label.
func (m *MenuItem) SetTitle(title string) { m.set(func() { m.title = title }) }

// SetTooltip changes the item tooltip (not displayed by this backend).
func (m *MenuItem) SetTooltip(tooltip string) { m.set(func() { m.tooltip = tooltip }) }

// Enable makes the item clickable.
func (m *MenuItem) Enable() { m.set(func() { m.disabled = false }) }

// Disable greys the item out.
func (m *MenuItem) Disable() { m.set(func() { m.disabled = true }) }

// Show makes the item visible.
func (m *MenuItem) Show() { m.set(func() { m.hidden = false }) }

// Hide removes the item from the menu until Show is called.
func (m *MenuItem) Hide() { m.set(func() { m.hidden = true }) }

// Clicked returns a channel receiving a value each time the item is activated.
func (m *MenuItem) Clicked() <-chan struct{} { return m.clicked }

// ---------------------------------------------------------------- menu popup

type menuRow struct {
	item      *MenuItem
	title     string
	enabled   bool
	separator bool
	rect      image.Rectangle // in menu window coordinates
}

type menuPopup struct {
	*popup
	rows     []menuRow
	hover    int // index into rows, -1 if none
	anchor   image.Point
	openedAt time.Time
	armed    bool // a release on an item activates it
}

func (t *Tray) openMenu(rootX, rootY int) {
	t.closeMenu()
	p, err := t.newPopup(t.atoms.typePopMenu,
		xproto.EventMaskButtonPress|xproto.EventMaskButtonRelease|xproto.EventMaskPointerMotion|xproto.EventMaskKeyPress)
	if err != nil {
		log.Printf("xembed: cannot create menu: %v", err)
		return
	}
	m := &menuPopup{popup: p, hover: -1, anchor: image.Pt(rootX, rootY), openedAt: time.Now()}
	t.menu = m
	if !m.rebuild() {
		t.closeMenu()
		return
	}

	// Grab pointer and keyboard so clicks outside close the menu and
	// keys navigate it. Retry briefly in case the window manager still holds
	// a grab from the click that opened us.
	const mask = xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease | xproto.EventMaskPointerMotion
	for i := 0; i < 20; i++ {
		r, err := xproto.GrabPointer(t.conn, false, m.win, mask,
			xproto.GrabModeAsync, xproto.GrabModeAsync, xproto.WindowNone, xproto.CursorNone,
			xproto.TimeCurrentTime).Reply()
		if err == nil && r.Status == xproto.GrabStatusSuccess {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	xproto.GrabKeyboard(t.conn, false, m.win, xproto.TimeCurrentTime, xproto.GrabModeAsync, xproto.GrabModeAsync)
}

func (t *Tray) closeMenu() {
	if t.menu == nil {
		return
	}
	xproto.UngrabPointer(t.conn, xproto.TimeCurrentTime)
	xproto.UngrabKeyboard(t.conn, xproto.TimeCurrentTime)
	t.menu.destroy()
	t.menu = nil
}

// rebuild lays out and redraws the menu from the current items. It returns
// false if there is nothing to show.
func (m *menuPopup) rebuild() bool {
	t := m.t
	t.mu.Lock()
	var rows []menuRow
	for _, it := range t.items {
		if it.hidden {
			continue
		}
		if it.separator {
			// no leading, trailing or doubled separators
			if len(rows) == 0 || rows[len(rows)-1].separator {
				continue
			}
			rows = append(rows, menuRow{separator: true})
			continue
		}
		rows = append(rows, menuRow{item: it, title: it.title, enabled: !it.disabled})
	}
	t.mu.Unlock()
	for len(rows) > 0 && rows[len(rows)-1].separator {
		rows = rows[:len(rows)-1]
	}
	if len(rows) == 0 {
		return false
	}

	border := 1
	padX := t.scale(14)
	rowH := t.prop.height + t.scale(8)
	sepH := t.scale(7)
	w := t.scale(160)
	for _, r := range rows {
		if !r.separator {
			w = max(w, t.prop.measure(r.title)+2*padX+2*border)
		}
	}
	y := border + t.scale(3)
	for i := range rows {
		h := rowH
		if rows[i].separator {
			h = sepH
		}
		rows[i].rect = image.Rect(border, y, w-border, y+h)
		y += h
	}
	h := y + t.scale(3) + border

	if m.hover >= len(rows) || (m.hover >= 0 && !rows[m.hover].enabled) {
		m.hover = -1
	}
	m.rows = rows

	img := newCanvas(w, h)
	for i, r := range rows {
		if r.separator {
			mid := r.rect.Min.Y + r.rect.Dy()/2
			draw.Draw(img, image.Rect(r.rect.Min.X+t.scale(6), mid, r.rect.Max.X-t.scale(6), mid+1),
				image.NewUniform(colSep), image.Point{}, draw.Src)
			continue
		}
		fg := colFg
		if !r.enabled {
			fg = colDisabled
		} else if i == m.hover {
			draw.Draw(img, r.rect, image.NewUniform(colHover), image.Point{}, draw.Src)
			fg = colHoverFg
		}
		t.prop.draw(img, r.rect.Min.X+padX-border, r.rect.Min.Y+(r.rect.Dy()-t.prop.height)/2, r.title, fg)
	}

	x, yy := m.x, m.y
	if !m.shown {
		// First layout: open at the pointer, flipping up/left near screen edges.
		sw, sh := int(t.screen.WidthInPixels), int(t.screen.HeightInPixels)
		x, yy = m.anchor.X+1, m.anchor.Y+1
		if yy+h > sh {
			yy = m.anchor.Y - h - 1
		}
		if x+w > sw {
			x = m.anchor.X - w - 1
		}
		x = max(0, min(x, sw-w))
		yy = max(0, min(yy, sh-h))
	}
	m.update(img, x, yy)
	return true
}

func (m *menuPopup) rowAt(x, y int) int {
	for i, r := range m.rows {
		if !r.separator && image.Pt(x, y).In(r.rect) {
			return i
		}
	}
	return -1
}

func (m *menuPopup) setHover(i int) {
	if i >= 0 && !m.rows[i].enabled {
		i = -1
	}
	if i != m.hover {
		m.hover = i
		m.rebuild()
	}
}

func (m *menuPopup) inside(x, y int) bool {
	return m.img != nil && image.Pt(x, y).In(m.img.Bounds())
}

// Event coordinates are relative to the menu window because of the pointer grab.

func (m *menuPopup) motion(e xproto.MotionNotifyEvent) {
	x, y := int(e.EventX), int(e.EventY)
	if !m.armed {
		dx, dy := int(e.RootX)-m.anchor.X, int(e.RootY)-m.anchor.Y
		if dx*dx+dy*dy > 9 {
			m.armed = true // press-drag-release selects
		}
	}
	m.setHover(m.rowAt(x, y))
}

func (m *menuPopup) buttonPress(e xproto.ButtonPressEvent) {
	if e.Event != m.win || !m.inside(int(e.EventX), int(e.EventY)) {
		m.t.closeMenu()
		return
	}
	m.armed = true
}

func (m *menuPopup) buttonRelease(e xproto.ButtonReleaseEvent) {
	i := -1
	if e.Event == m.win {
		i = m.rowAt(int(e.EventX), int(e.EventY))
	}
	// Ignore the release of the click that opened the menu, unless the
	// pointer was dragged onto an item.
	if !m.armed && time.Since(m.openedAt) < 400*time.Millisecond {
		m.armed = true
		if i < 0 {
			return
		}
	}
	m.armed = true
	if i >= 0 && m.rows[i].enabled {
		m.activate(i)
	}
}

func (m *menuPopup) key(sym xproto.Keysym) {
	switch sym {
	case keyEscape:
		m.t.closeMenu()
	case keyReturn, keyKPEnter:
		if m.hover >= 0 {
			m.activate(m.hover)
		}
	case keyUp, keyDown:
		step := 1
		if sym == keyUp {
			step = -1
		}
		n := len(m.rows)
		i := m.hover
		if i < 0 && step < 0 {
			i = n
		}
		for k := 0; k < n; k++ {
			i = (i + step + n) % n
			if m.rows[i].enabled && !m.rows[i].separator {
				m.setHover(i)
				return
			}
		}
	}
}

func (m *menuPopup) activate(i int) {
	it := m.rows[i].item
	m.t.closeMenu()
	select {
	case it.clicked <- struct{}{}:
	default:
	}
}
