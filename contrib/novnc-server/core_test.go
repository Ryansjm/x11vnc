package main

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestVNCEncryptKnownAnswer(t *testing.T) {
	// the password "password" and an all zero challenge; the answer was
	// computed separately with openssl (DES-ECB, key bytes bit reversed)
	got, err := vncEncrypt("password", make([]byte, 16))
	if err != nil {
		t.Fatal(err)
	}
	want := "ff97502e9422f089"
	if hex.EncodeToString(got[:8]) != want || hex.EncodeToString(got[8:]) != want {
		t.Fatalf("got %s", hex.EncodeToString(got))
	}
}

func TestCompactLength(t *testing.T) {
	cases := map[int][]byte{
		0: {0}, 127: {127}, 128: {0x80, 1}, 16383: {0xff, 0x7f},
		16384: {0x80, 0x80, 1}, 100000: {0xa0, 0x8d, 6},
	}
	for n, want := range cases {
		var b bytes.Buffer
		putCompact(&b, n)
		if !bytes.Equal(b.Bytes(), want) {
			t.Errorf("%d: got %v want %v", n, b.Bytes(), want)
		}
	}
}

func frame(w, h int) *Frame { return &Frame{W: w, H: h, Pix: make([]byte, w*h*4)} }

func TestDirtyRects(t *testing.T) {
	f := frame(300, 200)
	shadow := make([]byte, len(f.Pix))
	if r := dirtyRects(f, shadow, rect{0, 0, 300, 200}); len(r) != 0 {
		t.Fatalf("nothing changed, got %v", r)
	}
	// one pixel in the tile at (70, 70)
	f.Pix[(70*300+70)*4] = 9
	r := dirtyRects(f, shadow, rect{0, 0, 300, 200})
	if len(r) != 1 || r[0] != (rect{64, 64, 64, 64}) {
		t.Fatalf("got %v", r)
	}
	// outside what was asked for: not reported
	if r := dirtyRects(f, shadow, rect{0, 0, 64, 64}); len(r) != 0 {
		t.Fatalf("outside the request, got %v", r)
	}
	// a tall change is one rectangle, and a wide one is as well
	g := frame(300, 200)
	for y := 0; y < 200; y++ {
		g.Pix[(y*300+10)*4] = 1
	}
	r = dirtyRects(g, make([]byte, len(g.Pix)), rect{0, 0, 300, 200})
	if len(r) != 1 || r[0] != (rect{0, 0, 64, 200}) {
		t.Fatalf("tall: got %v", r)
	}
	// the edge of the area is not a full tile
	r = dirtyRects(g, make([]byte, len(g.Pix)), rect{0, 0, 30, 200})
	if len(r) != 1 || r[0] != (rect{0, 0, 30, 200}) {
		t.Fatalf("edge: got %v", r)
	}
}

func TestSplitRects(t *testing.T) {
	r := splitRects([]rect{{0, 0, 1100, 600}})
	area := 0
	for _, x := range r {
		if x.w > maxRect || x.h > maxRect {
			t.Fatalf("too big: %v", x)
		}
		area += x.w * x.h
	}
	if area != 1100*600 {
		t.Fatalf("area %d", area)
	}
}

func TestRawEncodingFormats(t *testing.T) {
	f := &Frame{W: 1, H: 1, Pix: []byte{0x30, 0x20, 0x10, 0}} // B, G, R
	var b bytes.Buffer
	encodeRaw(&b, f, rect{0, 0, 1, 1}, defaultFormat()) // R<<16 G<<8 B
	if !bytes.Equal(b.Bytes(), []byte{0x30, 0x20, 0x10, 0}) {
		t.Fatalf("little endian: %v", b.Bytes())
	}
	b.Reset()
	p := pixfmt{bpp: 32, depth: 24, rmax: 255, gmax: 255, bmax: 255, rs: 0, gs: 8, bs: 16, big: true}
	encodeRaw(&b, f, rect{0, 0, 1, 1}, p) // browser order, big endian
	if !bytes.Equal(b.Bytes(), []byte{0x00, 0x30, 0x20, 0x10}) {
		t.Fatalf("big endian: %v", b.Bytes())
	}
}

func TestClip(t *testing.T) {
	if r := (rect{-5, -5, 20, 20}).clip(10, 10); r != (rect{0, 0, 10, 10}) {
		t.Fatal(r)
	}
	if !(rect{50, 50, 5, 5}).clip(10, 10).empty() {
		t.Fatal("outside")
	}
}

func TestClipboardLatin1(t *testing.T) {
	if string(stringToLatin1("a é €")) != "a \xe9 ?" {
		t.Fatalf("%q", stringToLatin1("a é €"))
	}
	if latin1ToString([]byte{'a', 0xe9}) != "aé" {
		t.Fatal("decode")
	}
}
