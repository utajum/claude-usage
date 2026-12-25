//go:build linux || freebsd || openbsd || netbsd

package xembed

import (
	"image"
	"image/color"
	"image/draw"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// textStyle renders text with an embedded font. Block elements (U+2580..U+259F)
// and the triangles used as markers are drawn procedurally so the usage bars
// look the same whatever glyphs the font provides.
type textStyle struct {
	face    font.Face
	ascent  int
	descent int
	height  int // line height
	cellW   int // width of a procedurally drawn glyph
}

func newTextStyle(ttf []byte, points, dpi float64) (*textStyle, error) {
	f, err := opentype.Parse(ttf)
	if err != nil {
		return nil, err
	}
	face, err := opentype.NewFace(f, &opentype.FaceOptions{
		Size:    points,
		DPI:     dpi,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return nil, err
	}
	m := face.Metrics()
	s := &textStyle{
		face:    face,
		ascent:  m.Ascent.Ceil(),
		descent: m.Descent.Ceil(),
	}
	s.height = s.ascent + s.descent
	if adv, ok := face.GlyphAdvance('0'); ok {
		s.cellW = adv.Round()
	} else {
		s.cellW = s.height / 2
	}
	return s, nil
}

// newMonoStyle returns the fixed-width style used for the tooltip.
func newMonoStyle(points, dpi float64) (*textStyle, error) {
	return newTextStyle(gomono.TTF, points, dpi)
}

// newPropStyle returns the proportional style used for menu entries.
func newPropStyle(points, dpi float64) (*textStyle, error) {
	return newTextStyle(goregular.TTF, points, dpi)
}

func isDrawnGlyph(r rune) bool {
	return (r >= 0x2580 && r <= 0x259F) || r == 0x25C0 || r == 0x25C4 || r == 0x25B6 || r == 0x25BA
}

// measure returns the width of s in pixels.
func (st *textStyle) measure(s string) int {
	w := fixed.Int26_6(0)
	prev := rune(-1)
	for _, r := range s {
		if isDrawnGlyph(r) {
			w += fixed.I(st.cellW)
			prev = -1
			continue
		}
		if prev >= 0 {
			w += st.face.Kern(prev, r)
		}
		if adv, ok := st.face.GlyphAdvance(r); ok {
			w += adv
		}
		prev = r
	}
	return w.Ceil()
}

// draw renders s with its top-left corner at (x, top) and returns the x
// position after the last glyph.
func (st *textStyle) draw(dst draw.Image, x, top int, s string, col color.Color) int {
	baseline := top + st.ascent
	d := &font.Drawer{
		Dst:  dst,
		Src:  image.NewUniform(col),
		Face: st.face,
		Dot:  fixed.P(x, baseline),
	}
	prev := rune(-1)
	for _, r := range s {
		if isDrawnGlyph(r) {
			cx := d.Dot.X.Round()
			drawBlockGlyph(dst, r, image.Rect(cx, top, cx+st.cellW, top+st.height), st.ascent, col)
			d.Dot.X += fixed.I(st.cellW)
			prev = -1
			continue
		}
		if prev >= 0 {
			d.Dot.X += st.face.Kern(prev, r)
		}
		d.DrawString(string(r))
		prev = r
	}
	return d.Dot.X.Ceil()
}

// drawBlockGlyph draws a Unicode block element or triangle inside cell.
func drawBlockGlyph(dst draw.Image, r rune, cell image.Rectangle, ascent int, col color.Color) {
	w, h := cell.Dx(), cell.Dy()
	eighthW := func(n int) int { return (w*n + 4) / 8 }
	eighthH := func(n int) int { return (h*n + 4) / 8 }

	fill := func(rect image.Rectangle, alpha uint8) {
		src := image.NewUniform(col)
		if alpha == 0xff {
			draw.Draw(dst, rect.Intersect(cell), src, image.Point{}, draw.Over)
			return
		}
		draw.DrawMask(dst, rect.Intersect(cell), src, image.Point{},
			image.NewUniform(color.Alpha{A: alpha}), image.Point{}, draw.Over)
	}

	x0, y0, x1, y1 := cell.Min.X, cell.Min.Y, cell.Max.X, cell.Max.Y
	switch {
	case r == 0x2580: // upper half
		fill(image.Rect(x0, y0, x1, y0+h/2), 0xff)
	case r >= 0x2581 && r <= 0x2588: // lower 1/8 .. full block
		n := int(r-0x2581) + 1
		fill(image.Rect(x0, y1-eighthH(n), x1, y1), 0xff)
	case r >= 0x2589 && r <= 0x258F: // left 7/8 .. left 1/8
		n := 8 - int(r-0x2588)
		fill(image.Rect(x0, y0, x0+max(1, eighthW(n)), y1), 0xff)
	case r == 0x2590: // right half
		fill(image.Rect(x0+w/2, y0, x1, y1), 0xff)
	case r == 0x2591: // light shade
		fill(cell, 0x48)
	case r == 0x2592: // medium shade
		fill(cell, 0x80)
	case r == 0x2593: // dark shade
		fill(cell, 0xc0)
	case r == 0x2594: // upper 1/8
		fill(image.Rect(x0, y0, x1, y0+max(1, eighthH(1))), 0xff)
	case r == 0x2595: // right 1/8
		fill(image.Rect(x1-max(1, eighthW(1)), y0, x1, y1), 0xff)
	case r == 0x2596: // quadrant lower left
		fill(image.Rect(x0, y0+h/2, x0+w/2, y1), 0xff)
	case r == 0x2597: // quadrant lower right
		fill(image.Rect(x0+w/2, y0+h/2, x1, y1), 0xff)
	case r == 0x2598: // quadrant upper left
		fill(image.Rect(x0, y0, x0+w/2, y0+h/2), 0xff)
	case r == 0x259D: // quadrant upper right
		fill(image.Rect(x0+w/2, y0, x1, y0+h/2), 0xff)
	case r >= 0x2599 && r <= 0x259F: // remaining quadrant combinations: approximate
		fill(cell, 0x80)
	case r == 0x25C0 || r == 0x25C4 || r == 0x25B6 || r == 0x25BA: // triangles
		left := r == 0x25C0 || r == 0x25C4
		th := ascent * 2 / 3 // triangle height, centred on the x-height
		if th < 4 {
			th = 4
		}
		tw := min(w-2, th*3/4)
		cy := y0 + ascent - ascent/3
		tx0 := x0 + (w-tw)/2
		for dy := 0; dy < th; dy++ {
			// half-width of the triangle at this row, 0 at the tip
			frac := 1 - absf(float64(dy)-float64(th-1)/2)/(float64(th)/2)
			lw := int(float64(tw)*frac + 0.5)
			y := cy - th/2 + dy
			if left {
				fill(image.Rect(tx0+tw-lw, y, tx0+tw, y+1), 0xff)
			} else {
				fill(image.Rect(tx0, y, tx0+lw, y+1), 0xff)
			}
		}
	}
}

func absf(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
