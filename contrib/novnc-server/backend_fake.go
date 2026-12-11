package main

import (
	"fmt"
	"sync"
	"time"
)

// fakeBackend is a test picture on any system: two "monitors" side by side,
// one with changing colours and one with a moving square. Input is logged.
type fakeBackend struct {
	mu   sync.Mutex
	clip string
	seq  uint64
	t0   time.Time
}

func newFakeBackend() *fakeBackend { return &fakeBackend{t0: time.Now(), seq: 1} }

const fakeW, fakeH = 1280, 480

func (f *fakeBackend) Grab() (*Frame, error) {
	el := time.Since(f.t0).Seconds()
	pix := make([]byte, fakeW*fakeH*4)
	left := [3]byte{byte(128 + 127*sinish(el*0.5)), byte(128 + 127*sinish(el*0.3+2)), 90}
	sx := int(el*200) % (fakeW/2 - 60)
	sy := int(el*120) % (fakeH - 60)
	for y := 0; y < fakeH; y++ {
		for x := 0; x < fakeW; x++ {
			o := (y*fakeW + x) * 4
			if x < fakeW/2 {
				// a gradient with many colours, like a photograph
				pix[o], pix[o+1], pix[o+2] = left[2]+byte(x/6), left[1]+byte(y/4), left[0]+byte((x+y)/10)
			} else {
				// a grid and a square that moves (few colours, then busy)
				v := byte(40)
				if (x/32+y/32)%2 == 0 {
					v = 70
				}
				pix[o], pix[o+1], pix[o+2] = v, v, v
				lx := x - fakeW/2
				if lx >= sx && lx < sx+60 && y >= sy && y < sy+60 {
					pix[o], pix[o+1], pix[o+2] = 255, 255, 255
				}
			}
			pix[o+3] = 0
		}
	}
	return &Frame{W: fakeW, H: fakeH, Pix: pix}, nil
}

func sinish(x float64) float64 {
	x -= float64(int(x/6.2831853)) * 6.2831853
	if x > 3.1415926 {
		return -sinish(x - 3.1415926)
	}
	return 4 * x * (3.1415926 - x) / (3.1415926 * 3.1415926)
}

func (f *fakeBackend) Monitors() []Monitor {
	return []Monitor{
		{0, 0, fakeW / 2, fakeH, "FAKE-1"},
		{fakeW / 2, 0, fakeW / 2, fakeH, "FAKE-2"},
	}
}
func (f *fakeBackend) Key(keysym uint32, down bool) {
	fmt.Printf("fake: key %#x down=%v\n", keysym, down)
}
func (f *fakeBackend) Pointer(x, y int, b uint8) {
	fmt.Printf("fake: pointer %d,%d buttons=%#x\n", x, y, b)
}
func (f *fakeBackend) Clipboard() (string, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clip, f.seq
}
func (f *fakeBackend) SetClipboard(t string) {
	f.mu.Lock()
	f.clip = t
	f.seq++
	f.mu.Unlock()
	fmt.Printf("fake: clipboard set (%d chars)\n", len(t))
}
func (f *fakeBackend) ReleaseAll() {}
func (f *fakeBackend) Close()      {}
