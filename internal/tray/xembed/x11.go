//go:build linux || freebsd || openbsd || netbsd

package xembed

import (
	"fmt"
	"image"
	"strconv"
	"strings"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// X11 constants from the system tray and XEmbed specifications.
const (
	sysTrayRequestDock = 0
	xembedMapped       = 1 << 0
	xembedVersion      = 0
)

type atoms struct {
	trayS, trayOpcode, trayVisual             xproto.Atom
	manager, xembed, xembedInfo               xproto.Atom
	netWMName, utf8String                     xproto.Atom
	netWMWindowType, typeTooltip, typePopMenu xproto.Atom
}

func internAtom(c *xgb.Conn, name string) (xproto.Atom, error) {
	r, err := xproto.InternAtom(c, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, fmt.Errorf("intern atom %s: %w", name, err)
	}
	return r.Atom, nil
}

func internAtoms(c *xgb.Conn, screenNum int) (*atoms, error) {
	a := &atoms{}
	for _, it := range []struct {
		dst  *xproto.Atom
		name string
	}{
		{&a.trayS, fmt.Sprintf("_NET_SYSTEM_TRAY_S%d", screenNum)},
		{&a.trayOpcode, "_NET_SYSTEM_TRAY_OPCODE"},
		{&a.trayVisual, "_NET_SYSTEM_TRAY_VISUAL"},
		{&a.manager, "MANAGER"},
		{&a.xembed, "_XEMBED"},
		{&a.xembedInfo, "_XEMBED_INFO"},
		{&a.netWMName, "_NET_WM_NAME"},
		{&a.utf8String, "UTF8_STRING"},
		{&a.netWMWindowType, "_NET_WM_WINDOW_TYPE"},
		{&a.typeTooltip, "_NET_WM_WINDOW_TYPE_TOOLTIP"},
		{&a.typePopMenu, "_NET_WM_WINDOW_TYPE_POPUP_MENU"},
	} {
		atom, err := internAtom(c, it.name)
		if err != nil {
			return nil, err
		}
		*it.dst = atom
	}
	return a, nil
}

// Available reports whether an X11 system tray (XEmbed) is running on $DISPLAY.
func Available() bool {
	c, err := xgb.NewConn()
	if err != nil {
		return false
	}
	defer c.Close()

	sel, err := internAtom(c, fmt.Sprintf("_NET_SYSTEM_TRAY_S%d", c.DefaultScreen))
	if err != nil {
		return false
	}
	r, err := xproto.GetSelectionOwner(c, sel).Reply()
	return err == nil && r.Owner != xproto.WindowNone
}

func setStringProp(c *xgb.Conn, win xproto.Window, prop, typ xproto.Atom, value string) {
	xproto.ChangeProperty(c, xproto.PropModeReplace, win, prop, typ, 8, uint32(len(value)), []byte(value))
}

func setAtomProp(c *xgb.Conn, win xproto.Window, prop xproto.Atom, values ...xproto.Atom) {
	data := make([]uint32, len(values))
	for i, v := range values {
		data[i] = uint32(v)
	}
	setUint32Prop(c, win, prop, xproto.AtomAtom, data...)
}

func setUint32Prop(c *xgb.Conn, win xproto.Window, prop, typ xproto.Atom, values ...uint32) {
	buf := make([]byte, 4*len(values))
	for i, v := range values {
		xgb.Put32(buf[4*i:], v)
	}
	xproto.ChangeProperty(c, xproto.PropModeReplace, win, prop, typ, 32, uint32(len(values)), buf)
}

// setWindowNames sets WM_NAME, _NET_WM_NAME and WM_CLASS.
func setWindowNames(c *xgb.Conn, a *atoms, win xproto.Window, name string) {
	setStringProp(c, win, xproto.AtomWmName, xproto.AtomString, name)
	setStringProp(c, win, a.netWMName, a.utf8String, name)
	setStringProp(c, win, xproto.AtomWmClass, xproto.AtomString, "claude-usage\x00Claude-Usage\x00")
}

// pixelFormat describes how 32 bits-per-pixel ZPixmap images are laid out.
type pixelFormat struct {
	msbFirst bool
	maxBytes int // max payload of a single PutImage request
}

func newPixelFormat(c *xgb.Conn) (pixelFormat, error) {
	setup := xproto.Setup(c)
	pf := pixelFormat{
		msbFirst: setup.ImageByteOrder == xproto.ImageOrderMSBFirst,
		maxBytes: int(setup.MaximumRequestLength)*4 - 64,
	}
	for _, f := range setup.PixmapFormats {
		if (f.Depth == 24 || f.Depth == 32) && f.BitsPerPixel != 32 {
			return pf, fmt.Errorf("unsupported pixmap format: depth %d with %d bits per pixel", f.Depth, f.BitsPerPixel)
		}
	}
	return pf, nil
}

// putImage uploads img (premultiplied RGBA) to drawable at (0,0), splitting
// the upload so each request stays below the server's maximum request size.
func (pf pixelFormat) putImage(c *xgb.Conn, d xproto.Drawable, gc xproto.Gcontext, depth byte, img *image.RGBA) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	rowsPerReq := max(1, pf.maxBytes/(w*4))
	for y0 := 0; y0 < h; y0 += rowsPerReq {
		rows := min(rowsPerReq, h-y0)
		data := make([]byte, w*rows*4)
		i := 0
		for y := y0; y < y0+rows; y++ {
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			for x := 0; x < w; x++ {
				r, g, bl, a := img.Pix[off], img.Pix[off+1], img.Pix[off+2], img.Pix[off+3]
				if pf.msbFirst {
					data[i], data[i+1], data[i+2], data[i+3] = a, r, g, bl
				} else {
					data[i], data[i+1], data[i+2], data[i+3] = bl, g, r, a
				}
				off += 4
				i += 4
			}
		}
		xproto.PutImage(c, xproto.ImageFormatZPixmap, d, gc, uint16(w), uint16(rows),
			0, int16(y0), 0, depth, data)
	}
}

// getImage reads the current content of a window as an opaque RGBA image.
func (pf pixelFormat) getImage(c *xgb.Conn, d xproto.Drawable, w, h int) (*image.RGBA, error) {
	r, err := xproto.GetImage(c, xproto.ImageFormatZPixmap, d, 0, 0, uint16(w), uint16(h), 0xffffffff).Reply()
	if err != nil {
		return nil, err
	}
	if len(r.Data) < w*h*4 {
		return nil, fmt.Errorf("short image data: %d bytes for %dx%d", len(r.Data), w, h)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < w*h; i++ {
		p := r.Data[i*4 : i*4+4]
		o := img.Pix[i*4 : i*4+4]
		if pf.msbFirst {
			o[0], o[1], o[2] = p[1], p[2], p[3]
		} else {
			o[0], o[1], o[2] = p[2], p[1], p[0]
		}
		o[3] = 0xff
	}
	return img, nil
}

// screenDPI returns Xft.dpi from the X resource database, or 96.
func screenDPI(c *xgb.Conn, root xproto.Window) float64 {
	r, err := xproto.GetProperty(c, false, root, xproto.AtomResourceManager,
		xproto.AtomString, 0, 1<<16).Reply()
	if err != nil || r == nil {
		return 96
	}
	for _, line := range strings.Split(string(r.Value), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != "Xft.dpi" {
			continue
		}
		if dpi, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil && dpi >= 48 && dpi <= 480 {
			return dpi
		}
	}
	return 96
}

// keycodesFor returns the keycodes that produce any of the given keysyms.
func keycodesFor(c *xgb.Conn, keysyms ...xproto.Keysym) map[xproto.Keycode]xproto.Keysym {
	setup := xproto.Setup(c)
	count := byte(setup.MaxKeycode - setup.MinKeycode + 1)
	r, err := xproto.GetKeyboardMapping(c, setup.MinKeycode, count).Reply()
	out := map[xproto.Keycode]xproto.Keysym{}
	if err != nil || r.KeysymsPerKeycode == 0 {
		return out
	}
	want := map[xproto.Keysym]bool{}
	for _, k := range keysyms {
		want[k] = true
	}
	per := int(r.KeysymsPerKeycode)
	for i, ks := range r.Keysyms {
		if want[ks] {
			kc := xproto.Keycode(int(setup.MinKeycode) + i/per)
			if _, seen := out[kc]; !seen {
				out[kc] = ks
			}
		}
	}
	return out
}
