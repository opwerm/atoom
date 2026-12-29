package picture

import (
	"context"
	"image"
	"image/color"
)

// view is a picture as it is shown: turned by its orientation.
type view struct {
	src  image.RGBA64Image
	w, h int
	at   func(x, y int) color.RGBA64
	from func(x, y int) (int, int) // the point of src that is shown at x, y
}

// upright turns src by the EXIF orientation 1 to 8.
func upright(src image.RGBA64Image, orientation int) view {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	v := view{src: src, w: w, h: h}
	if orientation >= 5 {
		v.w, v.h = h, w
	}
	var turn func(x, y int) (int, int)
	switch orientation {
	case 2: // mirrored
		turn = func(x, y int) (int, int) { return w - 1 - x, y }
	case 3: // half turn
		turn = func(x, y int) (int, int) { return w - 1 - x, h - 1 - y }
	case 4: // upside down, mirrored
		turn = func(x, y int) (int, int) { return x, h - 1 - y }
	case 5: // transposed
		turn = func(x, y int) (int, int) { return y, x }
	case 6: // shown after a quarter turn clockwise
		turn = func(x, y int) (int, int) { return y, h - 1 - x }
	case 7: // transposed the other way
		turn = func(x, y int) (int, int) { return w - 1 - y, h - 1 - x }
	case 8: // shown after a quarter turn counterclockwise
		turn = func(x, y int) (int, int) { return w - 1 - y, x }
	default:
		turn = func(x, y int) (int, int) { return x, y }
	}
	v.from = func(x, y int) (int, int) {
		sx, sy := turn(x, y)
		return b.Min.X + sx, b.Min.Y + sy
	}
	v.at = func(x, y int) color.RGBA64 { return src.RGBA64At(v.from(x, y)) }
	return v
}

// opaque writes v with the colour of every pixel as it is stored and no transparency. It looks at ctx before each row.
func opaque(ctx context.Context, v view) (*image.RGBA, error) {
	// Where a source has transparency, its colour is read before it is weighed by it.
	colour := func(x, y int) (uint8, uint8, uint8) {
		c := v.src.RGBA64At(x, y)
		return high(uint64(c.R)), high(uint64(c.G)), high(uint64(c.B))
	}
	switch s := v.src.(type) {
	case *image.NRGBA:
		colour = func(x, y int) (uint8, uint8, uint8) {
			c := s.NRGBAAt(x, y)
			return c.R, c.G, c.B
		}
	case *image.NRGBA64:
		colour = func(x, y int) (uint8, uint8, uint8) {
			c := s.NRGBA64At(x, y)
			return high(uint64(c.R)), high(uint64(c.G)), high(uint64(c.B))
		}
	case *image.Paletted:
		colour = func(x, y int) (uint8, uint8, uint8) {
			i := int(s.ColorIndexAt(x, y))
			if i >= len(s.Palette) {
				return 0, 0, 0
			}
			if c, ok := s.Palette[i].(color.NRGBA); ok {
				return c.R, c.G, c.B
			}
			r, g, b, _ := s.Palette[i].RGBA()
			return high(uint64(r)), high(uint64(g)), high(uint64(b))
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, v.w, v.h))
	for y := range v.h {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row := out.Pix[y*out.Stride:]
		for x := range v.w {
			p := row[4*x : 4*x+4]
			p[0], p[1], p[2] = colour(v.from(x, y))
			p[3] = 0xff
		}
	}
	return out, nil
}

// high is the upper byte of a channel of 16 bits.
func high(v uint64) uint8 { return uint8(v >> 8) } //nolint:gosec // v is at most 0xffff

// canvas is the picture to be written: grey for a grey source, straight alpha where the source has any.
type canvas struct {
	img image.Image
	set func(x, y int, r, g, b, a uint64) // premultiplied, 16 bits
}

func newCanvas(src image.Image, w, h int, kind string) canvas {
	r := image.Rect(0, 0, w, h)
	switch src.(type) {
	case *image.Gray, *image.Gray16:
		g := image.NewGray(r)
		return canvas{g, func(x, y int, v, _, _, _ uint64) { g.Pix[y*g.Stride+x] = high(v) }}
	}
	if o, ok := src.(interface{ Opaque() bool }); kind == PNG && (!ok || !o.Opaque()) {
		m := image.NewNRGBA(r)
		return canvas{m, func(x, y int, cr, cg, cb, a uint64) {
			p := m.Pix[y*m.Stride+4*x:]
			if a == 0 {
				p[0], p[1], p[2], p[3] = 0, 0, 0, 0
				return
			}
			p[0] = high(min(cr*0xffff/a, 0xffff))
			p[1] = high(min(cg*0xffff/a, 0xffff))
			p[2] = high(min(cb*0xffff/a, 0xffff))
			p[3] = high(a)
		}}
	}
	m := image.NewRGBA(r)
	return canvas{m, func(x, y int, cr, cg, cb, _ uint64) {
		p := m.Pix[y*m.Stride+4*x:]
		p[0], p[1], p[2], p[3] = high(cr), high(cg), high(cb), 0xff
	}}
}

// resample writes v at w by h, each pixel the mean of the area of the source it covers. w and h are at most those of v, so one
// source row is held beside the result. It looks at ctx before each row.
func resample(ctx context.Context, v view, w, h int, kind string) (image.Image, error) {
	c := newCanvas(v.src, w, h, kind)
	// Widths are counted in units where a source pixel is w wide and a result pixel v.w wide; heights likewise. So every weight
	// is a whole number, and the weights of a result pixel add up to v.w times v.h.
	row := make([][4]uint64, w) // the source row last read, already narrowed to w
	have := -1
	narrow := func(sy int) {
		if sy == have {
			return
		}
		have = sy
		for x := range row {
			var sum [4]uint64
			left, right := x*v.w, (x+1)*v.w
			for sx := left / w; sx*w < right; sx++ {
				weight := uint64(min(right, (sx+1)*w) - max(left, sx*w)) //nolint:gosec // an overlap, above 0
				p := v.at(sx, sy)
				sum[0] += uint64(p.R) * weight
				sum[1] += uint64(p.G) * weight
				sum[2] += uint64(p.B) * weight
				sum[3] += uint64(p.A) * weight
			}
			row[x] = sum
		}
	}
	acc := make([][4]uint64, w)
	area := uint64(v.w) * uint64(v.h) //nolint:gosec // sizes of a picture
	for y := range h {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clear(acc)
		top, bottom := y*v.h, (y+1)*v.h
		for sy := top / h; sy*h < bottom; sy++ {
			weight := uint64(min(bottom, (sy+1)*h) - max(top, sy*h)) //nolint:gosec // an overlap, above 0
			narrow(sy)
			for x := range acc {
				for i := range acc[x] {
					acc[x][i] += row[x][i] * weight
				}
			}
		}
		for x, s := range acc {
			c.set(x, y, (s[0]+area/2)/area, (s[1]+area/2)/area, (s[2]+area/2)/area, (s[3]+area/2)/area)
		}
	}
	return c.img, nil
}
