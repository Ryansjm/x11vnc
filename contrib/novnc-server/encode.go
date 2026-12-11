package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"image/png"
)

const (
	tileSize = 64
	maxRect  = 512 // larger areas are sent in pieces, which also pipelines them

	encRaw       = 0
	encTight     = 7
	encTightPNG  = -260
	encDesktop   = -223
	encQuality0  = -32 // -32 (worst) to -23 (best)
	encNoVNCMon  = 0x6e564d34
	jpegDefaultQ = 6
)

// libvncserver's table, so quality levels mean the same as with x11vnc
var jpegQuality = [10]int{15, 29, 41, 42, 62, 77, 79, 86, 92, 100}

type rect struct{ x, y, w, h int }

func (r rect) empty() bool { return r.w <= 0 || r.h <= 0 }

func (r rect) clip(w, h int) rect {
	x0, y0, x1, y1 := r.x, r.y, r.x+r.w, r.y+r.h
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > w {
		x1 = w
	}
	if y1 > h {
		y1 = h
	}
	if x1 <= x0 || y1 <= y0 {
		return rect{}
	}
	return rect{x0, y0, x1 - x0, y1 - y0}
}

// pixfmt is the pixel format the client asked for.
type pixfmt struct {
	bpp, depth       int
	big              bool
	rmax, gmax, bmax int
	rs, gs, bs       uint
}

func defaultFormat() pixfmt {
	return pixfmt{bpp: 32, depth: 24, rmax: 255, gmax: 255, bmax: 255, rs: 16, gs: 8, bs: 0}
}

func (p pixfmt) bytes() []byte {
	b := make([]byte, 16)
	b[0], b[1] = byte(p.bpp), byte(p.depth)
	if p.big {
		b[2] = 1
	}
	b[3] = 1 // true colour
	binary.BigEndian.PutUint16(b[4:], uint16(p.rmax))
	binary.BigEndian.PutUint16(b[6:], uint16(p.gmax))
	binary.BigEndian.PutUint16(b[8:], uint16(p.bmax))
	b[10], b[11], b[12] = byte(p.rs), byte(p.gs), byte(p.bs)
	return b
}

func parseFormat(b []byte) (pixfmt, bool) {
	p := pixfmt{
		bpp: int(b[0]), depth: int(b[1]), big: b[2] != 0,
		rmax: int(binary.BigEndian.Uint16(b[4:])),
		gmax: int(binary.BigEndian.Uint16(b[6:])),
		bmax: int(binary.BigEndian.Uint16(b[8:])),
		rs:   uint(b[10]), gs: uint(b[11]), bs: uint(b[12]),
	}
	ok := b[3] != 0 && (p.bpp == 32 || p.bpp == 16) &&
		p.rmax > 0 && p.gmax > 0 && p.bmax > 0
	return p, ok
}

// dirtyRects finds what differs between the frame and what the client has
// (shadow), inside area. It works in tiles and joins neighbours.
func dirtyRects(f *Frame, shadow []byte, area rect) []rect {
	area = area.clip(f.W, f.H)
	if area.empty() {
		return nil
	}
	stride := f.W * 4
	var done, open []rect
	for ty := area.y; ty < area.y+area.h; ty += tileSize {
		th := tileSize
		if ty+th > area.y+area.h {
			th = area.y + area.h - ty
		}
		var runs []rect
		start := -1
		for tx := area.x; tx < area.x+area.w+tileSize; tx += tileSize {
			dirty := false
			if tx < area.x+area.w {
				tw := tileSize
				if tx+tw > area.x+area.w {
					tw = area.x + area.w - tx
				}
				for y := ty; y < ty+th; y++ {
					o := y*stride + tx*4
					if !bytes.Equal(f.Pix[o:o+tw*4], shadow[o:o+tw*4]) {
						dirty = true
						break
					}
				}
			}
			if dirty && start < 0 {
				start = tx
			} else if !dirty && start >= 0 {
				end := tx
				if end > area.x+area.w {
					end = area.x + area.w
				}
				runs = append(runs, rect{start, ty, end - start, th})
				start = -1
			}
		}
		// join with the rectangles above that have the same columns
		var next []rect
		for _, r := range runs {
			joined := false
			for i, o := range open {
				if o.x == r.x && o.w == r.w && o.y+o.h == r.y {
					open[i].h += r.h
					next = append(next, open[i])
					open[i].w = 0
					joined = true
					break
				}
			}
			if !joined {
				next = append(next, r)
			}
		}
		for _, o := range open {
			if o.w != 0 {
				done = append(done, o)
			}
		}
		open = next
	}
	done = append(done, open...)
	return splitRects(done)
}

func splitRects(in []rect) []rect {
	var out []rect
	for _, r := range in {
		for y := 0; y < r.h; y += maxRect {
			h := r.h - y
			if h > maxRect {
				h = maxRect
			}
			for x := 0; x < r.w; x += maxRect {
				w := r.w - x
				if w > maxRect {
					w = maxRect
				}
				out = append(out, rect{r.x + x, r.y + y, w, h})
			}
		}
	}
	return out
}

// remember copies what was sent into shadow
func remember(f *Frame, shadow []byte, r rect) {
	stride := f.W * 4
	for y := r.y; y < r.y+r.h; y++ {
		o := y*stride + r.x*4
		copy(shadow[o:o+r.w*4], f.Pix[o:o+r.w*4])
	}
}

func putRectHeader(b *bytes.Buffer, r rect, enc int32) {
	var h [12]byte
	binary.BigEndian.PutUint16(h[0:], uint16(r.x))
	binary.BigEndian.PutUint16(h[2:], uint16(r.y))
	binary.BigEndian.PutUint16(h[4:], uint16(r.w))
	binary.BigEndian.PutUint16(h[6:], uint16(r.h))
	binary.BigEndian.PutUint32(h[8:], uint32(enc))
	b.Write(h[:])
}

func encodeRaw(b *bytes.Buffer, f *Frame, r rect, p pixfmt) {
	stride := f.W * 4
	for y := r.y; y < r.y+r.h; y++ {
		row := f.Pix[y*stride+r.x*4 : y*stride+(r.x+r.w)*4]
		for i := 0; i+3 < len(row); i += 4 {
			bl, g, rd := int(row[i]), int(row[i+1]), int(row[i+2])
			v := uint32(rd*p.rmax/255)<<p.rs | uint32(g*p.gmax/255)<<p.gs | uint32(bl*p.bmax/255)<<p.bs
			switch {
			case p.bpp == 32 && p.big:
				b.Write([]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
			case p.bpp == 32:
				b.Write([]byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)})
			case p.big:
				b.Write([]byte{byte(v >> 8), byte(v)})
			default:
				b.Write([]byte{byte(v), byte(v >> 8)})
			}
		}
	}
}

func toImage(f *Frame, r rect) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, r.w, r.h))
	stride := f.W * 4
	for y := 0; y < r.h; y++ {
		src := f.Pix[(r.y+y)*stride+r.x*4:]
		dst := img.Pix[y*img.Stride:]
		for x := 0; x < r.w; x++ {
			dst[x*4], dst[x*4+1], dst[x*4+2], dst[x*4+3] = src[x*4+2], src[x*4+1], src[x*4], 255
		}
	}
	return img
}

// fewColours tells if a rectangle looks like text or a user interface,
// which JPEG would smear, by sampling it.
func fewColours(f *Frame, r rect) bool {
	seen := map[uint32]struct{}{}
	stride := f.W * 4
	for y := r.y; y < r.y+r.h; y += 3 {
		for x := r.x; x < r.x+r.w; x += 3 {
			o := y*stride + x*4
			seen[uint32(f.Pix[o])|uint32(f.Pix[o+1])<<8|uint32(f.Pix[o+2])<<16] = struct{}{}
			if len(seen) > 40 {
				return false
			}
		}
	}
	return true
}

func putCompact(b *bytes.Buffer, n int) {
	switch {
	case n < 128:
		b.WriteByte(byte(n))
	case n < 16384:
		b.WriteByte(byte(n&0x7f | 0x80))
		b.WriteByte(byte(n >> 7))
	default:
		b.WriteByte(byte(n&0x7f | 0x80))
		b.WriteByte(byte((n>>7)&0x7f | 0x80))
		b.WriteByte(byte(n >> 14))
	}
}

// encodeRect writes one rectangle, with the best encoding the client can use
func encodeRect(b *bytes.Buffer, f *Frame, r rect, p pixfmt, tight, tightPNG bool, quality int) {
	if r.w*r.h > 256 && tight {
		if tightPNG && fewColours(f, r) {
			var buf bytes.Buffer
			enc := png.Encoder{CompressionLevel: png.BestSpeed}
			if enc.Encode(&buf, toImage(f, r)) == nil {
				putRectHeader(b, r, encTightPNG)
				b.WriteByte(0xa0)
				putCompact(b, buf.Len())
				b.Write(buf.Bytes())
				return
			}
		}
		var buf bytes.Buffer
		if quality < 0 || quality > 9 {
			quality = jpegDefaultQ
		}
		if jpeg.Encode(&buf, toImage(f, r), &jpeg.Options{Quality: jpegQuality[quality]}) == nil {
			putRectHeader(b, r, encTight)
			b.WriteByte(0x90)
			putCompact(b, buf.Len())
			b.Write(buf.Bytes())
			return
		}
	}
	putRectHeader(b, r, encRaw)
	encodeRaw(b, f, r, p)
}
