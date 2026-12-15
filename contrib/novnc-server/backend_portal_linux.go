//go:build linux

package main

// Screen and input through the desktop portal (xdg-desktop-portal): the way
// KDE Plasma, GNOME and others let a program share the screen and send input.
// The picture arrives as a PipeWire stream; GStreamer (gst-launch-1.0 with
// the pipewire plugin) turns it into raw frames. Input goes through the
// RemoteDesktop portal. The first time, the desktop asks the user to allow it.

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	portalDest = "org.freedesktop.portal.Desktop"
	portalPath = "/org/freedesktop/portal/desktop"
	pRD        = "org.freedesktop.portal.RemoteDesktop"
	pSC        = "org.freedesktop.portal.ScreenCast"
)

type pStream struct {
	node       uint32
	x, y, w, h int
	haveSize   bool
	havePos    bool
	name       string

	mu   sync.Mutex
	pix  []byte
	have bool

	px, py int // place in the picture
}

type portalBackend struct {
	wlClipboard
	d       *dbusConn
	session string
	rd      bool
	streams []*pStream
	closing chan struct{}
	once    sync.Once

	rmu  sync.Mutex
	resp map[string]chan map[string]any

	lmu     sync.Mutex // the layout
	placed  []*pStream
	pmu     sync.Mutex // the pointer
	buttons uint8
	lastX   int
	lastY   int
	moved   bool
	kmu     sync.Mutex
	pressed map[uint32]bool
}

func tokenFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "novnc-server", "portal-token")
}

func newPortalBackend() (Backend, error) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		return nil, errors.New("gst-launch-1.0 is missing: install GStreamer with its PipeWire plugin " +
			"(Debian/Ubuntu: gstreamer1.0-tools gstreamer1.0-pipewire; Fedora: gstreamer1 pipewire-gstreamer; Arch: gst-plugin-pipewire)")
	}
	d, err := dbusConnect()
	if err != nil {
		return nil, err
	}
	p := &portalBackend{d: d, closing: make(chan struct{}), resp: map[string]chan map[string]any{}, pressed: map[uint32]bool{}}
	d.onSignal(p.signal)
	for _, rule := range []string{
		"type='signal',interface='org.freedesktop.portal.Request',member='Response'",
		"type='signal',interface='org.freedesktop.portal.Session',member='Closed'",
	} {
		if _, err := d.call("org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "AddMatch", "s", rule); err != nil {
			return nil, err
		}
	}
	if _, err := p.prop(pSC, "AvailableSourceTypes"); err != nil {
		return nil, fmt.Errorf("the desktop portal has no screen sharing (is xdg-desktop-portal and the backend for your desktop running?): %w", err)
	}
	_, rdErr := p.prop(pRD, "AvailableDeviceTypes")
	p.rd = rdErr == nil
	if !p.rd {
		wlLog("portal: this desktop has no RemoteDesktop portal: the picture works, the mouse and keyboard do not")
	}
	if err := p.setup(); err != nil {
		return nil, err
	}
	for _, s := range p.streams {
		go p.capture(s)
	}
	p.startClipboard()
	return p, nil
}

func (p *portalBackend) prop(iface, name string) (any, error) {
	rep, err := p.d.call(portalDest, portalPath, "org.freedesktop.DBus.Properties", "Get", "ss", iface, name)
	if err != nil {
		return nil, err
	}
	return (&dbusReader{b: rep.body}).value("v"), nil
}

func (p *portalBackend) signal(m *dbusMsg) {
	switch {
	case m.iface == "org.freedesktop.portal.Request" && m.member == "Response":
		r := &dbusReader{b: m.body}
		code, _ := r.value("u").(uint32)
		res, _ := r.value("a{sv}").(map[string]any)
		if res == nil {
			res = map[string]any{}
		}
		res["_code"] = code
		p.rmu.Lock()
		ch := p.resp[m.path]
		p.rmu.Unlock()
		if ch != nil {
			select {
			case ch <- res:
			default:
			}
		}
	case m.iface == "org.freedesktop.portal.Session" && m.member == "Closed" && m.path == p.session:
		wlLog("portal: the screen sharing session was closed by the desktop")
		p.stop()
	}
}

// request makes a portal call that answers through a Response signal.
func (p *portalBackend) request(iface, method, sig string, timeout time.Duration, mk func(opts map[string]dbusVar) []any) (map[string]any, error) {
	var tb [8]byte
	rand.Read(tb[:])
	token := "novnc" + hex.EncodeToString(tb[:])
	sender := strings.ReplaceAll(strings.TrimPrefix(p.d.unique, ":"), ".", "_")
	path := "/org/freedesktop/portal/desktop/request/" + sender + "/" + token
	ch := make(chan map[string]any, 1)
	p.rmu.Lock()
	p.resp[path] = ch
	p.rmu.Unlock()
	opts := map[string]dbusVar{"handle_token": {"s", token}}
	args := mk(opts)
	rep, err := p.d.call(portalDest, portalPath, iface, method, sig, args...)
	if err != nil {
		return nil, err
	}
	if got, _ := (&dbusReader{b: rep.body}).value("o").(string); got != "" && got != path {
		p.rmu.Lock()
		p.resp[got] = ch
		p.rmu.Unlock()
	}
	select {
	case res := <-ch:
		code, _ := res["_code"].(uint32)
		if code == 1 {
			return nil, errors.New("the request was refused or cancelled on the desktop")
		}
		if code != 0 {
			return nil, fmt.Errorf("the portal could not do %s (code %d)", method, code)
		}
		return res, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("no answer to %s (did you allow screen sharing in the dialog?)", method)
	case <-p.d.dead:
		return nil, p.d.err
	}
}

func (p *portalBackend) setup() error {
	var token string
	if f := tokenFile(); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			token = strings.TrimSpace(string(b))
		}
	}
	main := pSC
	if p.rd {
		main = pRD
	}
	res, err := p.request(main, "CreateSession", "a{sv}", 30*time.Second, func(o map[string]dbusVar) []any {
		o["session_handle_token"] = dbusVar{"s", "novnc" + strconv.Itoa(os.Getpid())}
		return []any{o}
	})
	if err != nil {
		return err
	}
	p.session, _ = res["session_handle"].(string)
	if p.session == "" {
		return errors.New("the portal gave no session")
	}
	persist := func(o map[string]dbusVar) {
		o["persist_mode"] = dbusVar{"u", uint32(2)}
		if token != "" {
			o["restore_token"] = dbusVar{"s", token}
		}
	}
	if p.rd {
		if _, err := p.request(pRD, "SelectDevices", "oa{sv}", 30*time.Second, func(o map[string]dbusVar) []any {
			o["types"] = dbusVar{"u", uint32(3)} // keyboard and pointer
			persist(o)
			return []any{p.session, o}
		}); err != nil {
			return err
		}
	}
	if _, err := p.request(pSC, "SelectSources", "oa{sv}", 30*time.Second, func(o map[string]dbusVar) []any {
		o["types"] = dbusVar{"u", uint32(1)} // monitors
		o["multiple"] = dbusVar{"b", true}
		o["cursor_mode"] = dbusVar{"u", uint32(2)} // cursor in the picture
		if !p.rd {
			persist(o)
		}
		return []any{p.session, o}
	}); err != nil {
		return err
	}
	wlLog("portal: waiting for the desktop to allow screen sharing (a dialog may be shown)")
	start := func(o map[string]dbusVar) []any { return []any{p.session, "", o} }
	if p.rd {
		res, err = p.request(pRD, "Start", "osa{sv}", 5*time.Minute, start)
	} else {
		res, err = p.request(pSC, "Start", "osa{sv}", 5*time.Minute, start)
	}
	if err != nil {
		return err
	}
	if t, _ := res["restore_token"].(string); t != "" {
		if f := tokenFile(); f != "" {
			os.MkdirAll(filepath.Dir(f), 0o700)
			os.WriteFile(f, []byte(t), 0o600)
		}
	}
	list, _ := res["streams"].([]any)
	for i, it := range list {
		sa, _ := it.([]any)
		if len(sa) < 2 {
			continue
		}
		node, _ := sa[0].(uint32)
		props, _ := sa[1].(map[string]any)
		s := &pStream{node: node, name: fmt.Sprintf("Screen %d", i+1)}
		if v, ok := props["position"].([]any); ok && len(v) == 2 {
			x, _ := v[0].(int32)
			y, _ := v[1].(int32)
			s.x, s.y, s.havePos = int(x), int(y), true
		}
		if v, ok := props["size"].([]any); ok && len(v) == 2 {
			w, _ := v[0].(int32)
			h, _ := v[1].(int32)
			s.w, s.h, s.haveSize = int(w), int(h), w > 0 && h > 0
		}
		if id, _ := props["id"].(string); id != "" {
			s.name = id
		}
		p.streams = append(p.streams, s)
	}
	if len(p.streams) == 0 {
		return errors.New("no screen was shared")
	}
	return nil
}

func (p *portalBackend) openRemote() (int, error) {
	rep, err := p.d.call(portalDest, portalPath, pSC, "OpenPipeWireRemote", "oa{sv}", p.session, map[string]dbusVar{})
	if err != nil {
		return -1, err
	}
	idx, _ := (&dbusReader{b: rep.body}).value("h").(uint32)
	if int(idx) >= len(rep.fds) {
		return -1, errors.New("no PipeWire connection came back")
	}
	return rep.fds[idx], nil
}

var capsRe = regexp.MustCompile(`width=\(int\)(\d+), height=\(int\)(\d+)`)

// probe finds the size of a stream that the portal did not tell us
func (p *portalBackend) probe(s *pStream) error {
	fd, err := p.openRemote()
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "pw")
	defer f.Close()
	cmd := exec.Command("gst-launch-1.0", "-v", "pipewiresrc", "fd=3", fmt.Sprintf("path=%d", s.node), "num-buffers=1", "!", "fakesink")
	cmd.ExtraFiles = []*os.File{f}
	out, _ := cmd.CombinedOutput()
	m := capsRe.FindSubmatch(out)
	if m == nil {
		return errors.New("could not find the size of the screen")
	}
	s.w, _ = strconv.Atoi(string(m[1]))
	s.h, _ = strconv.Atoi(string(m[2]))
	s.haveSize = true
	return nil
}

func (p *portalBackend) capture(s *pStream) {
	if !s.haveSize {
		if err := p.probe(s); err != nil {
			wlLog("portal: %s: %v", s.name, err)
			p.stop()
			return
		}
	}
	for {
		select {
		case <-p.closing:
			return
		default:
		}
		start := time.Now()
		if err := p.captureOnce(s); err != nil {
			wlLog("portal: %s: %v", s.name, err)
		}
		if time.Since(start) < 3*time.Second {
			select {
			case <-p.closing:
				return
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func (p *portalBackend) captureOnce(s *pStream) error {
	fd, err := p.openRemote()
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "pw")
	defer f.Close()
	caps := fmt.Sprintf("video/x-raw,format=BGRx,width=%d,height=%d,pixel-aspect-ratio=1/1", s.w, s.h)
	cmd := exec.Command("gst-launch-1.0", "-q", "pipewiresrc", "fd=3", fmt.Sprintf("path=%d", s.node),
		"always-copy=true", "!", "videorate", "drop-only=true", "max-rate=30", "!", "videoconvert", "!",
		"videoscale", "!", caps, "!", "fdsink", "fd=1")
	cmd.ExtraFiles = []*os.File{f}
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-p.closing:
			cmd.Process.Kill()
		case <-done:
		}
	}()
	defer close(done)
	rd := bufio.NewReaderSize(out, 1<<20)
	buf := make([]byte, s.w*s.h*4)
	for {
		if _, err := io.ReadFull(rd, buf); err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return fmt.Errorf("the video stream ended (%v)", err)
		}
		s.mu.Lock()
		if s.pix == nil || len(s.pix) != len(buf) {
			s.pix = make([]byte, len(buf))
		}
		copy(s.pix, buf)
		s.have = true
		s.mu.Unlock()
	}
}

func (p *portalBackend) stop() {
	p.once.Do(func() { close(p.closing); p.d.fail(errors.New("closed")) })
}

func (p *portalBackend) Close() {
	if p.session != "" {
		p.d.callNoReply("org.freedesktop.portal.Desktop", p.session, "org.freedesktop.portal.Session", "Close", "")
	}
	p.stop()
}

func (p *portalBackend) Grab() (*Frame, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-p.closing:
			return nil, errors.New("the screen sharing session has ended")
		default:
		}
		ready := true
		for _, s := range p.streams {
			s.mu.Lock()
			ready = ready && s.have
			s.mu.Unlock()
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			return nil, errors.New("no picture came from the desktop (is the PipeWire plugin for GStreamer installed?)")
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.lmu.Lock()
	defer p.lmu.Unlock()
	// where the screens are: the positions the portal gave, unless they are
	// missing or overlap, then side by side
	usePos := true
	for i, a := range p.streams {
		usePos = usePos && a.havePos
		for _, b := range p.streams[:i] {
			if a.x < b.x+b.w && b.x < a.x+a.w && a.y < b.y+b.h && b.y < a.y+a.h {
				usePos = false
			}
		}
	}
	minX, minY := math.MaxInt, math.MaxInt
	next := 0
	for _, s := range p.streams {
		if usePos {
			s.px, s.py = s.x, s.y
		} else {
			s.px, s.py = next, 0
			next += s.w
		}
		minX, minY = min(minX, s.px), min(minY, s.py)
	}
	W, H := 0, 0
	for _, s := range p.streams {
		s.px, s.py = s.px-minX, s.py-minY
		W, H = max(W, s.px+s.w), max(H, s.py+s.h)
	}
	if W <= 0 || H <= 0 || W > 16384 || H > 16384 {
		return nil, fmt.Errorf("the desktop has a strange size (%dx%d)", W, H)
	}
	pix := make([]byte, W*H*4)
	for _, s := range p.streams {
		s.mu.Lock()
		for y := 0; y < s.h; y++ {
			copy(pix[((s.py+y)*W+s.px)*4:], s.pix[y*s.w*4:(y+1)*s.w*4])
		}
		s.mu.Unlock()
	}
	p.placed = p.streams
	return &Frame{W: W, H: H, Pix: pix}, nil
}

func (p *portalBackend) Monitors() []Monitor {
	p.lmu.Lock()
	defer p.lmu.Unlock()
	var out []Monitor
	for _, s := range p.placed {
		out = append(out, Monitor{X: s.px, Y: s.py, W: s.w, H: s.h, Name: s.name})
	}
	return out
}

// ---- input ----

func (p *portalBackend) notify(method, sig string, args ...any) {
	if !p.rd {
		return
	}
	all := append([]any{p.session, map[string]dbusVar{}}, args...)
	p.d.callNoReply(portalDest, portalPath, pRD, method, sig, all...)
}

func (p *portalBackend) Pointer(x, y int, mask uint8) {
	if !p.rd {
		return
	}
	p.pmu.Lock()
	defer p.pmu.Unlock()
	if !p.moved || x != p.lastX || y != p.lastY {
		p.lmu.Lock()
		var best *pStream
		bestD := math.MaxFloat64
		for _, s := range p.placed {
			dx := math.Max(math.Max(float64(s.px-x), float64(x-(s.px+s.w-1))), 0)
			dy := math.Max(math.Max(float64(s.py-y), float64(y-(s.py+s.h-1))), 0)
			if d := dx*dx + dy*dy; d < bestD {
				best, bestD = s, d
			}
		}
		var node uint32
		var lx, ly float64
		if best != nil {
			node = best.node
			lx = math.Min(math.Max(float64(x-best.px), 0), float64(best.w-1))
			ly = math.Min(math.Max(float64(y-best.py), 0), float64(best.h-1))
		}
		p.lmu.Unlock()
		if best != nil {
			p.notify("NotifyPointerMotionAbsolute", "oa{sv}udd", node, lx, ly)
		}
		p.lastX, p.lastY, p.moved = x, y, true
	}
	changed := mask ^ p.buttons
	p.buttons = mask
	btn := func(bit uint8, code int32) {
		if changed&bit != 0 {
			st := uint32(0)
			if mask&bit != 0 {
				st = 1
			}
			p.notify("NotifyPointerButton", "oa{sv}iu", code, st)
		}
	}
	btn(1, 0x110)
	btn(2, 0x112)
	btn(4, 0x111)
	btn(0x80, 0x113)
	wheel := func(bit uint8, axis uint32, steps int32) {
		if changed&bit != 0 && mask&bit != 0 {
			p.notify("NotifyPointerAxisDiscrete", "oa{sv}ui", axis, steps)
		}
	}
	wheel(8, 0, -1)
	wheel(16, 0, 1)
	wheel(32, 1, -1)
	wheel(64, 1, 1)
}

func (p *portalBackend) Key(sym uint32, down bool) {
	if !p.rd {
		return
	}
	p.kmu.Lock()
	defer p.kmu.Unlock()
	if down {
		if p.pressed[sym] {
			return
		}
		p.pressed[sym] = true
		p.notify("NotifyKeyboardKeysym", "oa{sv}iu", int32(sym), uint32(1))
	} else if p.pressed[sym] {
		delete(p.pressed, sym)
		p.notify("NotifyKeyboardKeysym", "oa{sv}iu", int32(sym), uint32(0))
	}
}

func (p *portalBackend) ReleaseAll() {
	p.kmu.Lock()
	for sym := range p.pressed {
		p.notify("NotifyKeyboardKeysym", "oa{sv}iu", int32(sym), uint32(0))
		delete(p.pressed, sym)
	}
	p.kmu.Unlock()
	p.pmu.Lock()
	for bit, code := range map[uint8]int32{1: 0x110, 2: 0x112, 4: 0x111, 0x80: 0x113} {
		if p.buttons&bit != 0 {
			p.notify("NotifyPointerButton", "oa{sv}iu", code, uint32(0))
		}
	}
	p.buttons = 0
	p.pmu.Unlock()
}
