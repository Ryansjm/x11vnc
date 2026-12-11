//go:build windows && (amd64 || arm64)

package main

import (
	"errors"
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	pGetSystemMetrics   = user32.NewProc("GetSystemMetrics")
	pSetProcessDPIAware = user32.NewProc("SetProcessDPIAware")
	pGetDC              = user32.NewProc("GetDC")
	pReleaseDC          = user32.NewProc("ReleaseDC")
	pSetCursorPos       = user32.NewProc("SetCursorPos")
	pSendInput          = user32.NewProc("SendInput")
	pVkKeyScanW         = user32.NewProc("VkKeyScanW")
	pMapVirtualKeyW     = user32.NewProc("MapVirtualKeyW")
	pOpenClipboard      = user32.NewProc("OpenClipboard")
	pCloseClipboard     = user32.NewProc("CloseClipboard")
	pEmptyClipboard     = user32.NewProc("EmptyClipboard")
	pGetClipboardData   = user32.NewProc("GetClipboardData")
	pSetClipboardData   = user32.NewProc("SetClipboardData")
	pClipboardSeq       = user32.NewProc("GetClipboardSequenceNumber")
	pEnumDisplayMon     = user32.NewProc("EnumDisplayMonitors")
	pGetMonitorInfoW    = user32.NewProc("GetMonitorInfoW")
	pCreateWindowExW    = user32.NewProc("CreateWindowExW")
	pPeekMessageW       = user32.NewProc("PeekMessageW")
	pDispatchMessageW   = user32.NewProc("DispatchMessageW")

	pCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	pSelectObject       = gdi32.NewProc("SelectObject")
	pBitBlt             = gdi32.NewProc("BitBlt")
	pDeleteObject       = gdi32.NewProc("DeleteObject")
	pDeleteDC           = gdi32.NewProc("DeleteDC")

	pGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	pGlobalLock   = kernel32.NewProc("GlobalLock")
	pGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	pGlobalSize   = kernel32.NewProc("GlobalSize")
)

const (
	smXVirtual  = 76
	smYVirtual  = 77
	smCXVirtual = 78
	smCYVirtual = 79

	srcCopy    = 0x00CC0020
	captureBlt = 0x40000000

	cfUnicodeText = 13
	gmemMoveable  = 2

	inputMouse    = 0
	inputKeyboard = 1

	keyExtended = 0x1
	keyUp       = 0x2
	keyUnicode  = 0x4

	mouseLeftDown   = 0x2
	mouseLeftUp     = 0x4
	mouseRightDown  = 0x8
	mouseRightUp    = 0x10
	mouseMiddleDown = 0x20
	mouseMiddleUp   = 0x40
	mouseXDown      = 0x80
	mouseXUp        = 0x100
	mouseWheel      = 0x800
	mouseHWheel     = 0x1000
)

// ptrAt turns an address that Windows gave us into a pointer
func ptrAt(p uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&p)) }

type bitmapInfo struct {
	Size          uint32
	Width, Height int32
	Planes, Bits  uint16
	Compression   uint32
	SizeImage     uint32
	XPels, YPels  int32
	ClrUsed       uint32
	ClrImportant  uint32
	Colors        [4]byte
}

type rect32 struct{ L, T, R, B int32 }

type monitorInfoEx struct {
	Size    uint32
	Monitor rect32
	Work    rect32
	Flags   uint32
	Device  [32]uint16
}

// input is the INPUT structure of SendInput (64 bit layout)
type input struct {
	typ uint32
	_   uint32
	u   [32]byte
}

type pressedKey struct {
	vk, scan   uint16
	flags      uint32
	unicode    []uint16
	wrapShift  bool
	shiftEntry bool // is itself a shift key
}

type winBackend struct {
	mu       sync.Mutex // capture
	dc, bmp  uintptr
	oldBmp   uintptr
	bits     unsafe.Pointer
	w, h     int
	ox, oy   int
	last     *Frame
	lastWarn time.Time

	imu     sync.Mutex // input
	pressed map[uint32]*pressedKey
	buttons uint8
	curX    int
	curY    int
	moved   bool

	ui      chan func()
	hwnd    uintptr
	cmu     sync.Mutex // clipboard cache
	cseq    uint32
	ctext   string
	cloaded bool
	cfailed time.Time // when the clipboard last could not be opened
}

func newBackend(name string) (Backend, error) {
	if name != "auto" && name != "windows" {
		return nil, fmt.Errorf("unknown backend %q", name)
	}
	pSetProcessDPIAware.Call()
	b := &winBackend{pressed: map[uint32]*pressedKey{}, ui: make(chan func())}
	ready := make(chan error, 1)
	go b.uiThread(ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	if _, err := b.Grab(); err != nil {
		return nil, fmt.Errorf("cannot capture the screen: %w", err)
	}
	return b, nil
}

// uiThread owns a hidden window (the clipboard needs one) and answers its
// messages, which other programs wait for when they copy something.
func (b *winBackend) uiThread(ready chan<- error) {
	runtime.LockOSThread()
	class, _ := syscall.UTF16PtrFromString("STATIC")
	title, _ := syscall.UTF16PtrFromString("novnc-server")
	const hwndMessage = ^uintptr(2) // -3
	h, _, err := pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)),
		0, 0, 0, 0, 0, hwndMessage, 0, 0, 0)
	if h == 0 {
		ready <- fmt.Errorf("cannot create a window for the clipboard: %v", err)
		return
	}
	b.hwnd = h
	ready <- nil
	var msg [48]byte
	for {
		for {
			r, _, _ := pPeekMessageW.Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0, 1)
			if r == 0 {
				break
			}
			pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg[0])))
		}
		select {
		case f := <-b.ui:
			f()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (b *winBackend) onUI(f func()) {
	done := make(chan struct{})
	select {
	case b.ui <- func() { f(); close(done) }:
		<-done
	case <-time.After(3 * time.Second):
	}
}

func metric(i uintptr) int {
	r, _, _ := pGetSystemMetrics.Call(i)
	return int(int32(r))
}

func (b *winBackend) release() {
	if b.dc != 0 {
		pSelectObject.Call(b.dc, b.oldBmp)
		pDeleteObject.Call(b.bmp)
		pDeleteDC.Call(b.dc)
	}
	b.dc, b.bmp, b.bits = 0, 0, nil
}

func (b *winBackend) Grab() (*Frame, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	x, y := metric(smXVirtual), metric(smYVirtual)
	w, h := metric(smCXVirtual), metric(smCYVirtual)
	if w <= 0 || h <= 0 {
		return b.fail(errors.New("the screen has no size"))
	}
	if b.dc == 0 || w != b.w || h != b.h {
		b.release()
		screen, _, _ := pGetDC.Call(0)
		if screen == 0 {
			return b.fail(errors.New("GetDC failed"))
		}
		dc, _, _ := pCreateCompatibleDC.Call(screen)
		bi := bitmapInfo{Size: 40, Width: int32(w), Height: -int32(h), Planes: 1, Bits: 32}
		var bits unsafe.Pointer
		bmp, _, _ := pCreateDIBSection.Call(screen, uintptr(unsafe.Pointer(&bi)), 0,
			uintptr(unsafe.Pointer(&bits)), 0, 0)
		pReleaseDC.Call(0, screen)
		if dc == 0 || bmp == 0 || bits == nil {
			return b.fail(errors.New("cannot create a picture buffer"))
		}
		old, _, _ := pSelectObject.Call(dc, bmp)
		b.dc, b.bmp, b.oldBmp, b.bits, b.w, b.h = dc, bmp, old, bits, w, h
	}
	screen, _, _ := pGetDC.Call(0)
	if screen == 0 {
		return b.fail(errors.New("GetDC failed"))
	}
	r, _, _ := pBitBlt.Call(b.dc, 0, 0, uintptr(w), uintptr(h), screen, uintptr(x), uintptr(y), srcCopy|captureBlt)
	pReleaseDC.Call(0, screen)
	if r == 0 {
		return b.fail(errors.New("BitBlt failed (a locked screen or a secure prompt?)"))
	}
	b.ox, b.oy = x, y
	pix := make([]byte, w*h*4)
	copy(pix, unsafe.Slice((*byte)(b.bits), w*h*4))
	b.last = &Frame{W: w, H: h, Pix: pix}
	return b.last, nil
}

// fail keeps showing the last picture when a capture fails (for example on the
// lock screen), instead of dropping the clients.
func (b *winBackend) fail(err error) (*Frame, error) {
	if b.last == nil {
		return nil, err
	}
	if time.Since(b.lastWarn) > 10*time.Second {
		log.Printf("capture: %v (showing the last picture)", err)
		b.lastWarn = time.Now()
	}
	return b.last, nil
}

func (b *winBackend) Monitors() []Monitor {
	b.mu.Lock()
	ox, oy := b.ox, b.oy
	b.mu.Unlock()
	monMu.Lock()
	defer monMu.Unlock()
	monFound = nil
	pEnumDisplayMon.Call(0, 0, monCallback, 0)
	out := make([]Monitor, 0, len(monFound))
	for _, m := range monFound {
		m.X -= ox
		m.Y -= oy
		out = append(out, m)
	}
	return out
}

var (
	monMu       sync.Mutex
	monFound    []Monitor
	monCallback = syscall.NewCallback(func(hMon, hdc, rc, lparam uintptr) uintptr {
		var mi monitorInfoEx
		mi.Size = uint32(unsafe.Sizeof(mi))
		if r, _, _ := pGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
			name := strings.TrimPrefix(syscall.UTF16ToString(mi.Device[:]), `\\.\`)
			monFound = append(monFound, Monitor{
				X: int(mi.Monitor.L), Y: int(mi.Monitor.T),
				W: int(mi.Monitor.R - mi.Monitor.L), H: int(mi.Monitor.B - mi.Monitor.T), Name: name,
			})
		}
		return 1
	})
)

// ---- input ----

var specialKeys = map[uint32]pressedKey{
	0xff08: {vk: 0x08}, 0xff09: {vk: 0x09}, 0xff0d: {vk: 0x0d}, 0xff1b: {vk: 0x1b},
	0xff8d: {vk: 0x0d, flags: keyExtended}, 0xffff: {vk: 0x2e, flags: keyExtended},
	0xff50: {vk: 0x24, flags: keyExtended}, 0xff51: {vk: 0x25, flags: keyExtended},
	0xff52: {vk: 0x26, flags: keyExtended}, 0xff53: {vk: 0x27, flags: keyExtended},
	0xff54: {vk: 0x28, flags: keyExtended}, 0xff55: {vk: 0x21, flags: keyExtended},
	0xff56: {vk: 0x22, flags: keyExtended}, 0xff57: {vk: 0x23, flags: keyExtended},
	0xff63: {vk: 0x2d, flags: keyExtended},
	0xffe1: {vk: 0xa0, shiftEntry: true}, 0xffe2: {vk: 0xa1, flags: keyExtended, shiftEntry: true},
	0xffe3: {vk: 0xa2}, 0xffe4: {vk: 0xa3, flags: keyExtended},
	0xffe5: {vk: 0x14}, 0xffe9: {vk: 0xa4}, 0xffea: {vk: 0xa5, flags: keyExtended},
	0xffe7: {vk: 0x5b, flags: keyExtended}, 0xffeb: {vk: 0x5b, flags: keyExtended},
	0xffe8: {vk: 0x5c, flags: keyExtended}, 0xffec: {vk: 0x5c, flags: keyExtended},
	0xfe03: {vk: 0xa5, flags: keyExtended}, 0xff67: {vk: 0x5d, flags: keyExtended},
	0xff7f: {vk: 0x90, flags: keyExtended}, 0xff14: {vk: 0x91}, 0xff13: {vk: 0x13}, 0xff61: {vk: 0x2c},
	0xffaa: {vk: 0x6a}, 0xffab: {vk: 0x6b}, 0xffac: {vk: 0x6c}, 0xffad: {vk: 0x6d},
	0xffae: {vk: 0x6e}, 0xffaf: {vk: 0x6f, flags: keyExtended},
}

func init() {
	for i := uint32(0); i < 24; i++ { // F1 to F24
		specialKeys[0xffbe+i] = pressedKey{vk: uint16(0x70 + i)}
	}
	for i := uint32(0); i < 10; i++ { // keypad digits
		specialKeys[0xffb0+i] = pressedKey{vk: uint16(0x60 + i)}
	}
}

func sendKeyInput(vk, scan uint16, flags uint32) {
	var in input
	in.typ = inputKeyboard
	in.u[0], in.u[1] = byte(vk), byte(vk>>8)
	in.u[2], in.u[3] = byte(scan), byte(scan>>8)
	in.u[4], in.u[5], in.u[6], in.u[7] = byte(flags), byte(flags>>8), byte(flags>>16), byte(flags>>24)
	pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

func sendMouseInput(flags, data uint32) {
	var in input
	in.typ = inputMouse
	in.u[8], in.u[9], in.u[10], in.u[11] = byte(data), byte(data>>8), byte(data>>16), byte(data>>24)
	in.u[12], in.u[13], in.u[14], in.u[15] = byte(flags), byte(flags>>8), byte(flags>>16), byte(flags>>24)
	pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

func scanOf(vk uint16) uint16 {
	r, _, _ := pMapVirtualKeyW.Call(uintptr(vk), 0)
	return uint16(r)
}

func (b *winBackend) shiftDown() bool {
	for _, p := range b.pressed {
		if p.shiftEntry {
			return true
		}
	}
	return false
}

func (b *winBackend) translate(sym uint32) (*pressedKey, bool) {
	if k, ok := specialKeys[sym]; ok {
		k.scan = scanOf(k.vk)
		return &k, false
	}
	var ch rune
	switch {
	case sym >= 0x20 && sym <= 0x7e, sym >= 0xa0 && sym <= 0xff:
		ch = rune(sym)
	case sym&0xff000000 == 0x01000000:
		ch = rune(sym & 0xffffff)
	default:
		return nil, false
	}
	if ch <= 0xffff {
		r, _, _ := pVkKeyScanW.Call(uintptr(ch))
		res := int16(r)
		// a key of the layout, needing nothing but shift at most
		if res != -1 && (res>>8)&6 == 0 {
			vk := uint16(res & 0xff)
			return &pressedKey{vk: vk, scan: scanOf(vk)}, (res>>8)&1 != 0
		}
	}
	return &pressedKey{unicode: utf16.Encode([]rune{ch})}, false
}

func (b *winBackend) press(k *pressedKey) {
	if k.unicode != nil {
		for _, u := range k.unicode {
			sendKeyInput(0, u, keyUnicode)
		}
		return
	}
	sendKeyInput(k.vk, k.scan, k.flags)
}

func (b *winBackend) unpress(k *pressedKey) {
	if k.unicode != nil {
		for _, u := range k.unicode {
			sendKeyInput(0, u, keyUnicode|keyUp)
		}
		return
	}
	sendKeyInput(k.vk, k.scan, k.flags|keyUp)
}

func (b *winBackend) Key(sym uint32, down bool) {
	b.imu.Lock()
	defer b.imu.Unlock()
	cur, held := b.pressed[sym]
	if !down {
		if held {
			b.unpress(cur)
			if cur.wrapShift {
				sendKeyInput(0x10, scanOf(0x10), keyUp)
			}
			delete(b.pressed, sym)
		}
		return
	}
	if held { // the key repeats
		b.press(cur)
		return
	}
	k, needShift := b.translate(sym)
	if k == nil {
		return
	}
	if needShift && !b.shiftDown() {
		sendKeyInput(0x10, scanOf(0x10), 0)
		k.wrapShift = true
	}
	b.press(k)
	b.pressed[sym] = k
}

func (b *winBackend) Pointer(x, y int, mask uint8) {
	b.imu.Lock()
	defer b.imu.Unlock()
	b.mu.Lock()
	ox, oy := b.ox, b.oy
	b.mu.Unlock()
	if !b.moved || x != b.curX || y != b.curY {
		pSetCursorPos.Call(uintptr(int32(x+ox)), uintptr(int32(y+oy)))
		b.curX, b.curY, b.moved = x, y, true
	}
	changed := mask ^ b.buttons
	b.buttons = mask
	pair := func(bit uint8, down, up uint32) {
		if changed&bit != 0 {
			if mask&bit != 0 {
				sendMouseInput(down, 0)
			} else {
				sendMouseInput(up, 0)
			}
		}
	}
	pair(1, mouseLeftDown, mouseLeftUp)
	pair(2, mouseMiddleDown, mouseMiddleUp)
	pair(4, mouseRightDown, mouseRightUp)
	if changed&0x80 != 0 {
		if mask&0x80 != 0 {
			sendMouseInput(mouseXDown, 1)
		} else {
			sendMouseInput(mouseXUp, 1)
		}
	}
	// the wheel: one click on each press
	pulse := func(bit uint8, flags uint32, data int32) {
		if changed&bit != 0 && mask&bit != 0 {
			sendMouseInput(flags, uint32(data))
		}
	}
	pulse(8, mouseWheel, 120)
	pulse(16, mouseWheel, -120)
	pulse(32, mouseHWheel, -120)
	pulse(64, mouseHWheel, 120)
}

func (b *winBackend) ReleaseAll() {
	b.imu.Lock()
	defer b.imu.Unlock()
	for sym, k := range b.pressed {
		b.unpress(k)
		if k.wrapShift {
			sendKeyInput(0x10, scanOf(0x10), keyUp)
		}
		delete(b.pressed, sym)
	}
	for _, p := range [][3]uint32{{1, mouseLeftUp}, {2, mouseMiddleUp}, {4, mouseRightUp}} {
		if b.buttons&uint8(p[0]) != 0 {
			sendMouseInput(p[1], 0)
		}
	}
	b.buttons = 0
}

// ---- clipboard ----

func (b *winBackend) withClipboard(f func()) bool {
	ok := false
	b.onUI(func() {
		for i := 0; i < 10; i++ { // another program may have it open for a moment
			if r, _, _ := pOpenClipboard.Call(b.hwnd); r != 0 {
				ok = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if ok {
			defer pCloseClipboard.Call()
			f()
		}
	})
	return ok
}

func (b *winBackend) Clipboard() (string, uint64) {
	seq, _, _ := pClipboardSeq.Call()
	b.cmu.Lock()
	defer b.cmu.Unlock()
	if b.cloaded && uint32(seq) == b.cseq {
		return b.ctext, uint64(b.cseq)
	}
	if time.Since(b.cfailed) < 250*time.Millisecond {
		return b.ctext, uint64(b.cseq)
	}
	text := ""
	read := b.withClipboard(func() {
		h, _, _ := pGetClipboardData.Call(cfUnicodeText)
		if h == 0 {
			return
		}
		p, _, _ := pGlobalLock.Call(h)
		if p == 0 {
			return
		}
		defer pGlobalUnlock.Call(h)
		size, _, _ := pGlobalSize.Call(h)
		all := unsafe.Slice((*uint16)(ptrAt(p)), int(size)/2)
		u := all
		for i, c := range all {
			if c == 0 {
				u = all[:i]
				break
			}
		}
		text = strings.ReplaceAll(string(utf16.Decode(u)), "\r\n", "\n")
	})
	if read {
		b.cseq, b.ctext, b.cloaded = uint32(seq), text, true
	} else {
		b.cfailed = time.Now()
	}
	return b.ctext, uint64(b.cseq)
}

func (b *winBackend) SetClipboard(text string) {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	u := utf16.Encode([]rune(text))
	u = append(u, 0)
	b.withClipboard(func() {
		pEmptyClipboard.Call()
		h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(u)*2))
		if h == 0 {
			return
		}
		p, _, _ := pGlobalLock.Call(h)
		if p == 0 {
			return
		}
		copy(unsafe.Slice((*uint16)(ptrAt(p)), len(u)), u)
		pGlobalUnlock.Call(h)
		pSetClipboardData.Call(cfUnicodeText, h)
	})
}

func (b *winBackend) Close() {
	b.mu.Lock()
	b.release()
	b.mu.Unlock()
}
