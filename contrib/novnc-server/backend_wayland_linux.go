//go:build linux

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Wayland backend for compositors that have the wlroots protocols (sway,
// Hyprland, river, labwc, Wayfire, niri and others): the screen comes from
// wlr-screencopy, input goes in through the virtual pointer and virtual
// keyboard protocols, and the clipboard through wl-clipboard.

type wlOutput struct {
	global         uint32
	id, xdgID      uint32
	name, xdgName  string
	gx, gy         int
	modeW, modeH   int
	scale          int
	lx, ly, lw, lh int
	haveXdg        bool

	shm                *shmFile // used only while capturing
	pool, buf          uint32
	bw, bh, bstride    int
	bformat            uint32
	px, py, pw, ph     int // where it is in the picture
	llx, lly, llw, llh float64
}

type wlBackend struct {
	c  *wlConn
	t0 time.Time

	mu       sync.Mutex // the outputs and the layout
	outputs  []*wlOutput
	placed   []*wlOutput
	minLX    float64
	minLY    float64
	totLW    float64
	totLH    float64
	lastSeen time.Time

	shmG, scrG, xdgG, vpG, vkG, seatG wlGlobal
	shmID, scrID, xdgMgr              uint32
	scrVersion                        uint32
	vptr, vkbd                        uint32

	// pointer
	pmu     sync.Mutex
	buttons uint8
	px, py  int
	moved   bool

	// keyboard
	kmu     sync.Mutex
	kcName  [256]string
	kcSym   [256]uint32
	kcUsed  [256]uint64
	symKC   map[uint32]int
	pressed map[uint32]int
	tick    uint64
	keymap  *shmFile
	static  int // keycodes below this are fixed

	// clipboard
	cmu      sync.Mutex
	cseq     atomic.Uint64
	cread    uint64
	ctext    string
	haveClip bool
}

func newWaylandBackend() (*wlBackend, error) {
	c, err := wlConnect()
	if err != nil {
		return nil, fmt.Errorf("cannot connect to the Wayland compositor: %w", err)
	}
	b := &wlBackend{c: c, t0: time.Now(), symKC: map[uint32]int{}, pressed: map[uint32]int{}}
	if err := c.startRegistry(b.onGlobal, b.onRemove); err != nil {
		return nil, err
	}
	if err := c.roundtrip(); err != nil {
		return nil, err
	}
	if b.shmID == 0 {
		return nil, errors.New("the compositor has no wl_shm")
	}
	if b.scrID == 0 {
		return nil, errors.New("this compositor does not offer wlr-screencopy (GNOME and KDE need the portal route, which is not there yet)")
	}
	b.mu.Lock()
	n := len(b.outputs)
	b.mu.Unlock()
	if n == 0 {
		return nil, errors.New("no outputs found")
	}
	if b.seatG.name != 0 {
		seat := c.bind(b.seatG, 1, func(uint16, *wlReader) {})
		if b.vpG.name != 0 {
			mgr := c.bind(b.vpG, 1, func(uint16, *wlReader) {})
			b.vptr = c.create(func(uint16, *wlReader) {}, mgr, 0, func(id uint32) *wlWriter { return (&wlWriter{}).u32(seat).u32(id) })
		} else {
			wlLog("no virtual pointer protocol: the mouse will not work")
		}
		if b.vkG.name != 0 {
			mgr := c.bind(b.vkG, 1, func(uint16, *wlReader) {})
			b.vkbd = c.create(func(uint16, *wlReader) {}, mgr, 0, func(id uint32) *wlWriter { return (&wlWriter{}).u32(seat).u32(id) })
			b.initKeymap()
		} else {
			wlLog("no virtual keyboard protocol: the keyboard will not work")
		}
	}
	if err := c.roundtrip(); err != nil {
		return nil, err
	}
	b.startClipboard()
	return b, nil
}

func (b *wlBackend) onGlobal(g wlGlobal) {
	c := b.c
	switch g.iface {
	case "wl_shm":
		b.shmG = g
		b.shmID = c.bind(g, 1, func(uint16, *wlReader) {})
	case "zwlr_screencopy_manager_v1":
		b.scrG = g
		b.scrVersion = g.version
		if b.scrVersion > 3 {
			b.scrVersion = 3
		}
		b.scrID = c.bind(g, 3, func(uint16, *wlReader) {})
	case "zxdg_output_manager_v1":
		b.xdgG = g
		b.xdgMgr = c.bind(g, 3, func(uint16, *wlReader) {})
		b.mu.Lock()
		for _, o := range b.outputs {
			b.attachXdg(o)
		}
		b.mu.Unlock()
	case "zwlr_virtual_pointer_manager_v1":
		b.vpG = g
	case "zwp_virtual_keyboard_manager_v1":
		b.vkG = g
	case "wl_seat":
		if b.seatG.name == 0 {
			b.seatG = g
		}
	case "wl_output":
		o := &wlOutput{global: g.name, scale: 1}
		o.id = c.bind(g, 4, b.outputEvent(o))
		b.mu.Lock()
		b.outputs = append(b.outputs, o)
		if b.xdgMgr != 0 {
			b.attachXdg(o)
		}
		b.mu.Unlock()
	}
}

func (b *wlBackend) onRemove(name uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, o := range b.outputs {
		if o.global == name {
			b.outputs = append(b.outputs[:i], b.outputs[i+1:]...)
			return
		}
	}
}

// attachXdg asks for the position and size on the desktop (b.mu is held)
func (b *wlBackend) attachXdg(o *wlOutput) {
	if o.xdgID != 0 {
		return
	}
	o.xdgID = b.c.create(func(op uint16, r *wlReader) {
		b.mu.Lock()
		defer b.mu.Unlock()
		switch op {
		case 0:
			o.lx, o.ly = int(r.i32()), int(r.i32())
		case 1:
			o.lw, o.lh = int(r.i32()), int(r.i32())
			o.haveXdg = o.lw > 0 && o.lh > 0
		case 3:
			o.xdgName = r.str()
		}
	}, b.xdgMgr, 1, func(id uint32) *wlWriter { return (&wlWriter{}).u32(id).u32(o.id) })
}

func (b *wlBackend) outputEvent(o *wlOutput) wlHandler {
	return func(op uint16, r *wlReader) {
		b.mu.Lock()
		defer b.mu.Unlock()
		switch op {
		case 0: // geometry
			o.gx, o.gy = int(r.i32()), int(r.i32())
		case 1: // mode
			flags := r.u32()
			w, h := int(r.i32()), int(r.i32())
			if flags&1 != 0 {
				o.modeW, o.modeH = w, h
			}
		case 3:
			if s := int(r.i32()); s > 0 {
				o.scale = s
			}
		case 4:
			o.name = r.str()
		}
	}
}

// ---- picture ----

const (
	shmARGB8888 = 0
	shmXRGB8888 = 1
	shmXBGR8888 = 0x34324258
	shmABGR8888 = 0x34324241
)

func (b *wlBackend) ensureBuffer(o *wlOutput, format uint32, w, h, stride int) (uint32, error) {
	if o.shm != nil && o.bformat == format && o.bw == w && o.bh == h && o.bstride == stride {
		return o.buf, nil
	}
	b.freeBuffer(o)
	shm, err := newShmFile(stride * h)
	if err != nil {
		return 0, err
	}
	c := b.c
	o.pool = c.create(func(uint16, *wlReader) {}, b.shmID, 0,
		func(id uint32) *wlWriter { return (&wlWriter{}).u32(id).i32(int32(stride * h)) }, shm.fd)
	o.buf = c.create(func(uint16, *wlReader) {}, o.pool, 0,
		func(id uint32) *wlWriter {
			return (&wlWriter{}).u32(id).i32(0).i32(int32(w)).i32(int32(h)).i32(int32(stride)).u32(format)
		})
	o.shm, o.bformat, o.bw, o.bh, o.bstride = shm, format, w, h, stride
	return o.buf, nil
}

func (b *wlBackend) freeBuffer(o *wlOutput) {
	if o.shm == nil {
		return
	}
	b.c.send(o.buf, 0, nil)  // wl_buffer.destroy
	b.c.send(o.pool, 1, nil) // wl_shm_pool.destroy
	o.shm.free()
	o.shm = nil
}

// capture copies the picture of one output; the result is B, G, R, unused.
func (b *wlBackend) capture(o *wlOutput) ([]byte, int, int, error) {
	done := make(chan error, 1)
	var (
		format     uint32
		w, h, strd int
		flags      uint32
		haveBuf    bool
		frame      uint32
	)
	finish := func(err error) {
		select {
		case done <- err:
		default:
		}
	}
	copyNow := func() {
		buf, err := b.ensureBuffer(o, format, w, h, strd)
		if err != nil {
			finish(err)
			return
		}
		b.c.send(frame, 0, (&wlWriter{}).u32(buf)) // copy
	}
	frame = b.c.create(func(op uint16, r *wlReader) {
		switch op {
		case 0: // buffer
			format, w, h, strd = r.u32(), int(r.u32()), int(r.u32()), int(r.u32())
			haveBuf = true
			if b.scrVersion < 3 {
				copyNow()
			}
		case 1:
			flags = r.u32()
		case 2:
			finish(nil)
		case 3:
			finish(errors.New("the compositor could not copy the screen"))
		case 6: // buffer_done
			if haveBuf {
				copyNow()
			}
		}
	}, b.scrID, 0, func(id uint32) *wlWriter { frame = id; return (&wlWriter{}).u32(id).i32(0).u32(o.id) })
	select {
	case err := <-done:
		if err != nil {
			b.c.send(frame, 1, nil)
			return nil, 0, 0, err
		}
	case <-b.c.dead:
		return nil, 0, 0, b.c.err
	case <-time.After(3 * time.Second):
		b.c.send(frame, 1, nil)
		return nil, 0, 0, errors.New("timed out waiting for the screen copy")
	}
	b.c.send(frame, 1, nil) // destroy
	swap := false
	switch format {
	case shmARGB8888, shmXRGB8888:
	case shmXBGR8888, shmABGR8888:
		swap = true
	default:
		return nil, 0, 0, fmt.Errorf("unsupported pixel format %#x", format)
	}
	src := o.shm.data
	out := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		sy := y
		if flags&1 != 0 { // upside down
			sy = h - 1 - y
		}
		row := src[sy*strd : sy*strd+w*4]
		dst := out[y*w*4 : (y+1)*w*4]
		copy(dst, row)
		if swap {
			for i := 0; i+3 < len(dst); i += 4 {
				dst[i], dst[i+2] = dst[i+2], dst[i]
			}
		}
	}
	return out, w, h, nil
}

func (b *wlBackend) Grab() (*Frame, error) {
	b.mu.Lock()
	outs := append([]*wlOutput(nil), b.outputs...)
	b.mu.Unlock()
	if len(outs) == 0 {
		return nil, errors.New("no outputs")
	}
	type shot struct {
		o    *wlOutput
		pix  []byte
		w, h int
	}
	var shots []shot
	for _, o := range outs {
		pix, w, h, err := b.capture(o)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.label(), err)
		}
		shots = append(shots, shot{o, pix, w, h})
	}
	// Where things are: the compositor gives positions in its own units
	// (logical); the picture is in pixels, so outputs with a larger scale
	// get their pixels, and everything is placed by the largest ratio.
	b.mu.Lock()
	defer b.mu.Unlock()
	minX, minY := math.MaxFloat64, math.MaxFloat64
	maxX, maxY := -math.MaxFloat64, -math.MaxFloat64
	ratio := 1.0
	for i := range shots {
		o, s := shots[i].o, &shots[i]
		lx, ly, lw, lh := float64(o.lx), float64(o.ly), float64(o.lw), float64(o.lh)
		if !o.haveXdg {
			sc := float64(o.scale)
			if sc < 1 {
				sc = 1
			}
			lx, ly, lw, lh = float64(o.gx), float64(o.gy), float64(s.w)/sc, float64(s.h)/sc
		}
		o.llx, o.lly, o.llw, o.llh = lx, ly, lw, lh
		o.pw, o.ph = s.w, s.h
		minX, minY = math.Min(minX, lx), math.Min(minY, ly)
		maxX, maxY = math.Max(maxX, lx+lw), math.Max(maxY, ly+lh)
		if r := float64(s.w) / lw; r > ratio {
			ratio = r
		}
	}
	W, H := 0, 0
	for i := range shots {
		o := shots[i].o
		o.px = int(math.Round((o.llx - minX) * ratio))
		o.py = int(math.Round((o.lly - minY) * ratio))
		W, H = max(W, o.px+o.pw), max(H, o.py+o.ph)
	}
	if W > 16384 || H > 16384 || W <= 0 || H <= 0 {
		return nil, fmt.Errorf("the desktop has a strange size (%dx%d)", W, H)
	}
	pix := make([]byte, W*H*4)
	for _, s := range shots {
		for y := 0; y < s.h; y++ {
			copy(pix[((s.o.py+y)*W+s.o.px)*4:], s.pix[y*s.w*4:(y+1)*s.w*4])
		}
	}
	b.placed = nil
	for _, s := range shots {
		b.placed = append(b.placed, s.o)
	}
	b.minLX, b.minLY, b.totLW, b.totLH = minX, minY, maxX-minX, maxY-minY
	return &Frame{W: W, H: H, Pix: pix}, nil
}

func (o *wlOutput) label() string {
	switch {
	case o.xdgName != "":
		return o.xdgName
	case o.name != "":
		return o.name
	}
	return fmt.Sprintf("output %d", o.global)
}

func (b *wlBackend) Monitors() []Monitor {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Monitor
	for _, o := range b.placed {
		out = append(out, Monitor{X: o.px, Y: o.py, W: o.pw, H: o.ph, Name: o.label()})
	}
	return out
}

// ---- mouse ----

func (b *wlBackend) now() uint32 { return uint32(time.Since(b.t0).Milliseconds()) }

func (b *wlBackend) Pointer(x, y int, mask uint8) {
	if b.vptr == 0 {
		return
	}
	b.pmu.Lock()
	defer b.pmu.Unlock()
	c := b.c
	if !b.moved || x != b.px || y != b.py {
		b.mu.Lock()
		var best *wlOutput
		bestD := math.MaxFloat64
		for _, o := range b.placed {
			dx := math.Max(math.Max(float64(o.px-x), float64(x-(o.px+o.pw-1))), 0)
			dy := math.Max(math.Max(float64(o.py-y), float64(y-(o.py+o.ph-1))), 0)
			if d := dx*dx + dy*dy; d < bestD {
				best, bestD = o, d
			}
		}
		var ax, ay, tw, th uint32
		if best != nil {
			cx := math.Min(math.Max(float64(x-best.px), 0), float64(best.pw-1))
			cy := math.Min(math.Max(float64(y-best.py), 0), float64(best.ph-1))
			gx := best.llx + cx*best.llw/float64(best.pw) - b.minLX
			gy := best.lly + cy*best.llh/float64(best.ph) - b.minLY
			ax, ay = uint32(math.Max(gx, 0)), uint32(math.Max(gy, 0))
			tw, th = uint32(math.Ceil(b.totLW)), uint32(math.Ceil(b.totLH))
		}
		b.mu.Unlock()
		if tw > 0 && th > 0 {
			c.send(b.vptr, 1, (&wlWriter{}).u32(b.now()).u32(ax).u32(ay).u32(tw).u32(th))
			c.send(b.vptr, 4, nil) // frame
		}
		b.px, b.py, b.moved = x, y, true
	}
	changed := mask ^ b.buttons
	b.buttons = mask
	button := func(bit uint8, code uint32) {
		if changed&bit != 0 {
			state := uint32(0)
			if mask&bit != 0 {
				state = 1
			}
			c.send(b.vptr, 2, (&wlWriter{}).u32(b.now()).u32(code).u32(state))
			c.send(b.vptr, 4, nil)
		}
	}
	button(1, 0x110)    // BTN_LEFT
	button(2, 0x112)    // BTN_MIDDLE
	button(4, 0x111)    // BTN_RIGHT
	button(0x80, 0x113) // BTN_SIDE (back)
	wheel := func(bit uint8, axis uint32, dir int32) {
		if changed&bit != 0 && mask&bit != 0 {
			c.send(b.vptr, 5, (&wlWriter{}).u32(0)) // axis_source: wheel
			c.send(b.vptr, 7, (&wlWriter{}).u32(b.now()).u32(axis).fixed(float64(dir)*15).i32(dir))
			c.send(b.vptr, 4, nil)
		}
	}
	wheel(8, 0, -1) // up is negative
	wheel(16, 0, 1)
	wheel(32, 1, -1)
	wheel(64, 1, 1)
}

// ---- keyboard ----

type keyDef struct {
	sym  uint32
	name string
}

var modKeys = []keyDef{
	{0xffe1, "Shift_L"}, {0xffe2, "Shift_R"}, {0xffe3, "Control_L"}, {0xffe4, "Control_R"},
	{0xffe5, "Caps_Lock"}, {0xffe9, "Alt_L"}, {0xffea, "Alt_R"}, {0xffeb, "Super_L"},
	{0xffec, "Super_R"}, {0xff7f, "Num_Lock"}, {0xfe03, "ISO_Level3_Shift"},
}

// which modifier a key is (xkb names)
var modOf = map[string]string{
	"Shift_L": "Shift", "Shift_R": "Shift", "Control_L": "Control", "Control_R": "Control",
	"Caps_Lock": "Lock", "Alt_L": "Mod1", "Alt_R": "Mod1", "Super_L": "Mod4", "Super_R": "Mod4",
	"Num_Lock": "Mod2", "ISO_Level3_Shift": "Mod5",
}

func staticKeys() []keyDef {
	k := append([]keyDef{}, modKeys...)
	k = append(k,
		keyDef{0xff08, "BackSpace"}, keyDef{0xff09, "Tab"}, keyDef{0xff0d, "Return"},
		keyDef{0xff1b, "Escape"}, keyDef{0xffff, "Delete"}, keyDef{0xff50, "Home"},
		keyDef{0xff51, "Left"}, keyDef{0xff52, "Up"}, keyDef{0xff53, "Right"},
		keyDef{0xff54, "Down"}, keyDef{0xff55, "Page_Up"}, keyDef{0xff56, "Page_Down"},
		keyDef{0xff57, "End"}, keyDef{0xff63, "Insert"}, keyDef{0xff67, "Menu"},
		keyDef{0xff61, "Print"}, keyDef{0xff13, "Pause"}, keyDef{0xff14, "Scroll_Lock"},
		keyDef{0xff8d, "KP_Enter"}, keyDef{0xffaa, "KP_Multiply"}, keyDef{0xffab, "KP_Add"},
		keyDef{0xffac, "KP_Separator"}, keyDef{0xffad, "KP_Subtract"},
		keyDef{0xffae, "KP_Decimal"}, keyDef{0xffaf, "KP_Divide"})
	for i := 0; i < 12; i++ {
		k = append(k, keyDef{uint32(0xffbe + i), fmt.Sprintf("F%d", i+1)})
	}
	for i := 0; i < 10; i++ {
		k = append(k, keyDef{uint32(0xffb0 + i), fmt.Sprintf("KP_%d", i)})
	}
	for c := uint32(0x20); c <= 0x7e; c++ {
		k = append(k, keyDef{c, fmt.Sprintf("U%04X", c)})
	}
	return k
}

func (b *wlBackend) initKeymap() {
	kc := 9
	for _, k := range staticKeys() {
		b.kcName[kc], b.kcSym[kc] = k.name, k.sym
		b.symKC[k.sym] = kc
		kc++
	}
	b.static = kc
	b.uploadKeymap()
}

func (b *wlBackend) keymapText() string {
	var s strings.Builder
	s.WriteString("xkb_keymap {\nxkb_keycodes \"novnc\" {\n minimum = 8;\n maximum = 255;\n")
	for kc := 9; kc < 256; kc++ {
		if b.kcName[kc] != "" {
			fmt.Fprintf(&s, " <K%d> = %d;\n", kc, kc)
		}
	}
	s.WriteString("};\nxkb_types \"novnc\" { include \"complete\" };\n")
	s.WriteString("xkb_compatibility \"novnc\" { include \"complete\" };\nxkb_symbols \"novnc\" {\n")
	mods := map[string][]string{}
	for kc := 9; kc < 256; kc++ {
		if n := b.kcName[kc]; n != "" {
			fmt.Fprintf(&s, " key <K%d> { [ %s ] };\n", kc, n)
			if m, ok := modOf[n]; ok {
				mods[m] = append(mods[m], fmt.Sprintf("<K%d>", kc))
			}
		}
	}
	for m, keys := range mods {
		fmt.Fprintf(&s, " modifier_map %s { %s };\n", m, strings.Join(keys, ", "))
	}
	s.WriteString("};\n};\n")
	return s.String()
}

func (b *wlBackend) uploadKeymap() {
	text := b.keymapText() + "\x00"
	f, err := newShmFile(len(text))
	if err != nil {
		wlLog("keymap: %v", err)
		return
	}
	copy(f.data, text)
	b.c.send(b.vkbd, 0, (&wlWriter{}).u32(1).u32(uint32(len(text))), f.fd)
	if b.keymap != nil {
		b.keymap.free() // the compositor has read the old one long ago
	}
	b.keymap = f
}

// keycodeFor finds the key for a keysym, adding it to the keymap if needed
func (b *wlBackend) keycodeFor(sym uint32) (int, bool) {
	b.tick++
	if kc, ok := b.symKC[sym]; ok {
		b.kcUsed[kc] = b.tick
		return kc, true
	}
	var name string
	switch {
	case sym >= 0xa0 && sym <= 0xff:
		name = fmt.Sprintf("U%04X", sym)
	case sym&0xff000000 == 0x01000000 && sym&0xffffff > 0xff && sym&0xffffff <= 0x10ffff:
		name = fmt.Sprintf("U%04X", sym&0xffffff)
	default:
		return 0, false
	}
	victim, oldest := -1, uint64(math.MaxUint64)
	held := map[int]bool{}
	for _, kc := range b.pressed {
		held[kc] = true
	}
	for kc := b.static; kc < 256; kc++ {
		if held[kc] {
			continue
		}
		if b.kcName[kc] == "" { // never used
			victim = kc
			break
		}
		if b.kcUsed[kc] < oldest {
			victim, oldest = kc, b.kcUsed[kc]
		}
	}
	if victim < 0 {
		return 0, false
	}
	if old := b.kcSym[victim]; old != 0 {
		delete(b.symKC, old)
	}
	b.kcName[victim], b.kcSym[victim], b.kcUsed[victim] = name, sym, b.tick
	b.symKC[sym] = victim
	b.uploadKeymap()
	return victim, true
}

func (b *wlBackend) Key(sym uint32, down bool) {
	if b.vkbd == 0 {
		return
	}
	b.kmu.Lock()
	defer b.kmu.Unlock()
	if !down {
		if kc, ok := b.pressed[sym]; ok {
			b.c.send(b.vkbd, 1, (&wlWriter{}).u32(b.now()).u32(uint32(kc-8)).u32(0))
			delete(b.pressed, sym)
		}
		return
	}
	if _, held := b.pressed[sym]; held { // programs repeat held keys themselves
		return
	}
	kc, ok := b.keycodeFor(sym)
	if !ok {
		return
	}
	b.c.send(b.vkbd, 1, (&wlWriter{}).u32(b.now()).u32(uint32(kc-8)).u32(1))
	b.pressed[sym] = kc
}

func (b *wlBackend) ReleaseAll() {
	b.kmu.Lock()
	for sym, kc := range b.pressed {
		b.c.send(b.vkbd, 1, (&wlWriter{}).u32(b.now()).u32(uint32(kc-8)).u32(0))
		delete(b.pressed, sym)
	}
	b.kmu.Unlock()
	b.pmu.Lock()
	for i, code := range map[uint8]uint32{1: 0x110, 2: 0x112, 4: 0x111, 0x80: 0x113} {
		_ = i
		if b.buttons&i != 0 && b.vptr != 0 {
			b.c.send(b.vptr, 2, (&wlWriter{}).u32(b.now()).u32(code).u32(0))
			b.c.send(b.vptr, 4, nil)
		}
	}
	b.buttons = 0
	b.pmu.Unlock()
}

// ---- clipboard (wl-clipboard) ----

func (b *wlBackend) startClipboard() {
	if _, err := exec.LookPath("wl-paste"); err != nil {
		wlLog("wl-clipboard is not installed: the clipboard is off")
		return
	}
	go func() {
		for {
			cmd := exec.Command("wl-paste", "--watch", "echo", "x")
			out, err := cmd.StdoutPipe()
			if err == nil && cmd.Start() == nil {
				sc := bufio.NewScanner(out)
				for sc.Scan() {
					b.cseq.Add(1)
				}
				cmd.Wait()
			}
			time.Sleep(2 * time.Second)
		}
	}()
}

func (b *wlBackend) Clipboard() (string, uint64) {
	seq := b.cseq.Load()
	b.cmu.Lock()
	defer b.cmu.Unlock()
	if b.haveClip && seq == b.cread {
		return b.ctext, seq
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "text").Output()
	if err != nil {
		out = nil // nothing there, or not text
	}
	b.ctext, b.cread, b.haveClip = string(out), seq, true
	return b.ctext, seq
}

func (b *wlBackend) SetClipboard(text string) {
	if _, err := exec.LookPath("wl-copy"); err != nil {
		return
	}
	args := []string{}
	if text == "" {
		args = append(args, "--clear")
	}
	cmd := exec.Command("wl-copy", args...)
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		wlLog("wl-copy: %v", err)
	}
}

func (b *wlBackend) Close() {}
