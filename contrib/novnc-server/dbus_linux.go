//go:build linux

package main

// A small D-Bus client: just enough to talk to the desktop portal. No
// libraries; it speaks the wire protocol (little endian only) and can pass
// file descriptors.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

type dbusVar struct {
	sig string
	v   any
}

type dbusPath string

type dbusMsg struct {
	typ, flags                 byte
	serial, reply              uint32
	path, iface, member, errNm string
	dest, sender, sig          string
	body                       []byte
	fds                        []int
}

type dbusConn struct {
	c      *net.UnixConn
	wmu    sync.Mutex
	serial uint32

	mu       sync.Mutex
	pending  map[uint32]chan *dbusMsg
	handlers []func(*dbusMsg)
	unique   string
	dead     chan struct{}
	err      error

	rbuf []byte
	rfds []int
}

func dbusAddress() (string, error) {
	addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if addr == "" {
		if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
			if _, err := os.Stat(d + "/bus"); err == nil {
				return "unix:path=" + d + "/bus", nil
			}
		}
		return "", errors.New("no D-Bus session bus found (DBUS_SESSION_BUS_ADDRESS is not set)")
	}
	return addr, nil
}

func dbusConnect() (*dbusConn, error) {
	addr, err := dbusAddress()
	if err != nil {
		return nil, err
	}
	var ua *net.UnixAddr
	for _, part := range strings.Split(addr, ";") {
		if !strings.HasPrefix(part, "unix:") {
			continue
		}
		for _, kv := range strings.Split(part[5:], ",") {
			switch {
			case strings.HasPrefix(kv, "path="):
				ua = &net.UnixAddr{Name: kv[5:], Net: "unix"}
			case strings.HasPrefix(kv, "abstract="):
				ua = &net.UnixAddr{Name: "@" + kv[9:], Net: "unix"}
			}
		}
		if ua != nil {
			break
		}
	}
	if ua == nil {
		return nil, fmt.Errorf("cannot use the D-Bus address %q", addr)
	}
	conn, err := net.DialUnix("unix", nil, ua)
	if err != nil {
		return nil, err
	}
	d := &dbusConn{c: conn, pending: map[uint32]chan *dbusMsg{}, dead: make(chan struct{})}
	if err := d.auth(); err != nil {
		conn.Close()
		return nil, err
	}
	go d.readLoop()
	rep, err := d.call("org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "Hello", "")
	if err != nil {
		return nil, err
	}
	r := &dbusReader{b: rep.body}
	d.unique, _ = r.value("s").(string)
	return d, nil
}

func (d *dbusConn) auth() error {
	uid := strconv.Itoa(os.Getuid())
	hex := ""
	for _, c := range []byte(uid) {
		hex += fmt.Sprintf("%02x", c)
	}
	if _, err := d.c.Write([]byte("\x00AUTH EXTERNAL " + hex + "\r\n")); err != nil {
		return err
	}
	line, err := d.readLine()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("D-Bus refused the login: %s", line)
	}
	d.c.Write([]byte("NEGOTIATE_UNIX_FD\r\n"))
	line, err = d.readLine()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "AGREE_UNIX_FD") {
		return fmt.Errorf("the bus does not pass file descriptors: %s", line)
	}
	_, err = d.c.Write([]byte("BEGIN\r\n"))
	return err
}

func (d *dbusConn) readLine() (string, error) {
	var line []byte
	one := make([]byte, 1)
	for {
		if _, err := d.c.Read(one); err != nil {
			return "", err
		}
		line = append(line, one[0])
		if len(line) >= 2 && line[len(line)-2] == '\r' && line[len(line)-1] == '\n' {
			return string(line[:len(line)-2]), nil
		}
		if len(line) > 4096 {
			return "", errors.New("D-Bus login line too long")
		}
	}
}

// ---- encoding ----

type dbusWriter struct {
	b   []byte
	fds []int
}

func (w *dbusWriter) align(n int) {
	for len(w.b)%n != 0 {
		w.b = append(w.b, 0)
	}
}
func (w *dbusWriter) u32(v uint32) { w.align(4); w.b = binary.LittleEndian.AppendUint32(w.b, v) }
func (w *dbusWriter) str(s string) {
	w.u32(uint32(len(s)))
	w.b = append(w.b, s...)
	w.b = append(w.b, 0)
}
func (w *dbusWriter) sigStr(s string) {
	w.b = append(w.b, byte(len(s)))
	w.b = append(w.b, s...)
	w.b = append(w.b, 0)
}

// oneType returns the first complete type in a signature
func oneType(sig string) string {
	switch sig[0] {
	case 'a':
		return "a" + oneType(sig[1:])
	case '(', '{':
		open, closeCh := sig[0], byte(')')
		if open == '{' {
			closeCh = '}'
		}
		depth := 0
		for i := 0; i < len(sig); i++ {
			if sig[i] == open {
				depth++
			} else if sig[i] == closeCh {
				depth--
				if depth == 0 {
					return sig[:i+1]
				}
			}
		}
		return sig
	}
	return sig[:1]
}

func (w *dbusWriter) value(sig string, v any) error {
	switch sig[0] {
	case 'y':
		w.b = append(w.b, v.(byte))
	case 'b':
		x := uint32(0)
		if v.(bool) {
			x = 1
		}
		w.u32(x)
	case 'u':
		w.u32(v.(uint32))
	case 'i':
		w.u32(uint32(v.(int32)))
	case 'x':
		w.align(8)
		w.b = binary.LittleEndian.AppendUint64(w.b, uint64(v.(int64)))
	case 't':
		w.align(8)
		w.b = binary.LittleEndian.AppendUint64(w.b, v.(uint64))
	case 'd':
		w.align(8)
		w.b = binary.LittleEndian.AppendUint64(w.b, math.Float64bits(v.(float64)))
	case 's':
		w.str(v.(string))
	case 'o':
		switch p := v.(type) {
		case string:
			w.str(p)
		case dbusPath:
			w.str(string(p))
		}
	case 'g':
		w.sigStr(v.(string))
	case 'h':
		w.fds = append(w.fds, v.(int))
		w.u32(uint32(len(w.fds) - 1))
	case 'v':
		vv := v.(dbusVar)
		w.sigStr(vv.sig)
		return w.value(vv.sig, vv.v)
	case 'a':
		if sig != "a{sv}" {
			return fmt.Errorf("cannot send arrays of type %q", sig)
		}
		w.align(4)
		lenPos := len(w.b)
		w.b = append(w.b, 0, 0, 0, 0)
		w.align(8)
		start := len(w.b)
		for k, x := range v.(map[string]dbusVar) {
			w.align(8)
			w.str(k)
			if err := w.value("v", x); err != nil {
				return err
			}
		}
		binary.LittleEndian.PutUint32(w.b[lenPos:], uint32(len(w.b)-start))
	default:
		return fmt.Errorf("cannot send type %q", sig)
	}
	return nil
}

func (d *dbusConn) send(typ, flags byte, path, dest, iface, member, sig string, reply uint32, args []any, ch chan *dbusMsg) (uint32, error) {
	body := &dbusWriter{}
	rest := sig
	for i := 0; rest != ""; i++ {
		t := oneType(rest)
		if i >= len(args) {
			return 0, errors.New("too few arguments")
		}
		if err := body.value(t, args[i]); err != nil {
			return 0, err
		}
		rest = rest[len(t):]
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	d.serial++
	serial := d.serial
	if ch != nil {
		d.mu.Lock()
		d.pending[serial] = ch
		d.mu.Unlock()
	}
	h := &dbusWriter{}
	h.b = append(h.b, 'l', typ, flags, 1)
	h.b = binary.LittleEndian.AppendUint32(h.b, uint32(len(body.b)))
	h.b = binary.LittleEndian.AppendUint32(h.b, serial)
	h.b = append(h.b, 0, 0, 0, 0) // fields length, filled in below
	lenPos := len(h.b) - 4
	h.align(8)
	start := len(h.b)
	field := func(code byte, sg string, v any) {
		h.align(8)
		h.b = append(h.b, code)
		h.sigStr(sg)
		h.value(sg, v)
	}
	if path != "" {
		field(1, "o", path)
	}
	if iface != "" {
		field(2, "s", iface)
	}
	if member != "" {
		field(3, "s", member)
	}
	if dest != "" {
		field(6, "s", dest)
	}
	if reply != 0 {
		field(5, "u", reply)
	}
	if sig != "" {
		field(8, "g", sig)
	}
	if len(body.fds) > 0 {
		field(9, "u", uint32(len(body.fds)))
	}
	binary.LittleEndian.PutUint32(h.b[lenPos:], uint32(len(h.b)-start))
	h.align(8)
	msg := append(h.b, body.b...)
	var oob []byte
	if len(body.fds) > 0 {
		oob = syscall.UnixRights(body.fds...)
	}
	if _, _, err := d.c.WriteMsgUnix(msg, oob, nil); err != nil {
		return 0, err
	}
	return serial, nil
}

// call sends a method call and waits for the answer.
func (d *dbusConn) call(dest, path, iface, member, sig string, args ...any) (*dbusMsg, error) {
	ch := make(chan *dbusMsg, 1)
	if _, err := d.send(1, 0, path, dest, iface, member, sig, 0, args, ch); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.typ == 3 {
			text := ""
			if m.sig != "" && m.sig[0] == 's' {
				text, _ = (&dbusReader{b: m.body}).value("s").(string)
			}
			return nil, fmt.Errorf("%s: %s", m.errNm, text)
		}
		return m, nil
	case <-d.dead:
		return nil, d.err
	}
}

func (d *dbusConn) callNoReply(dest, path, iface, member, sig string, args ...any) {
	d.send(1, 1, path, dest, iface, member, sig, 0, args, nil)
}

func (d *dbusConn) onSignal(h func(*dbusMsg)) {
	d.mu.Lock()
	d.handlers = append(d.handlers, h)
	d.mu.Unlock()
}

func (d *dbusConn) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err == nil {
		d.err = err
		close(d.dead)
	}
}

// ---- decoding ----

type dbusReader struct {
	b   []byte
	pos int
}

func alignOf(c byte) int {
	switch c {
	case 'n', 'q':
		return 2
	case 'b', 'i', 'u', 's', 'o', 'a', 'h':
		return 4
	case 'x', 't', 'd', '(', '{':
		return 8
	}
	return 1
}

func (r *dbusReader) align(n int) {
	for r.pos%n != 0 {
		r.pos++
	}
}

func (r *dbusReader) need(n int) bool { return r.pos+n <= len(r.b) }

func (r *dbusReader) value(sig string) any {
	if sig == "" {
		return nil
	}
	r.align(alignOf(sig[0]))
	switch sig[0] {
	case 'y':
		if !r.need(1) {
			return nil
		}
		r.pos++
		return r.b[r.pos-1]
	case 'b', 'u', 'h':
		if !r.need(4) {
			return nil
		}
		v := binary.LittleEndian.Uint32(r.b[r.pos:])
		r.pos += 4
		if sig[0] == 'b' {
			return v != 0
		}
		return v
	case 'i':
		if !r.need(4) {
			return nil
		}
		v := int32(binary.LittleEndian.Uint32(r.b[r.pos:]))
		r.pos += 4
		return v
	case 'n', 'q':
		if !r.need(2) {
			return nil
		}
		v := binary.LittleEndian.Uint16(r.b[r.pos:])
		r.pos += 2
		if sig[0] == 'n' {
			return int16(v)
		}
		return v
	case 'x', 't', 'd':
		if !r.need(8) {
			return nil
		}
		v := binary.LittleEndian.Uint64(r.b[r.pos:])
		r.pos += 8
		switch sig[0] {
		case 'x':
			return int64(v)
		case 'd':
			return math.Float64frombits(v)
		}
		return v
	case 's', 'o':
		if !r.need(4) {
			return nil
		}
		n := int(binary.LittleEndian.Uint32(r.b[r.pos:]))
		r.pos += 4
		if !r.need(n + 1) {
			return nil
		}
		s := string(r.b[r.pos : r.pos+n])
		r.pos += n + 1
		return s
	case 'g':
		if !r.need(1) {
			return nil
		}
		n := int(r.b[r.pos])
		r.pos++
		if !r.need(n + 1) {
			return nil
		}
		s := string(r.b[r.pos : r.pos+n])
		r.pos += n + 1
		return s
	case 'v':
		inner, _ := r.value("g").(string)
		return r.value(inner)
	case '(':
		var out []any
		rest := sig[1 : len(sig)-1]
		for rest != "" {
			t := oneType(rest)
			out = append(out, r.value(t))
			rest = rest[len(t):]
		}
		return out
	case 'a':
		if !r.need(4) {
			return nil
		}
		n := int(binary.LittleEndian.Uint32(r.b[r.pos:]))
		r.pos += 4
		elem := oneType(sig[1:])
		r.align(alignOf(elem[0]))
		end := r.pos + n
		if end > len(r.b) {
			return nil
		}
		if elem == "y" {
			v := append([]byte(nil), r.b[r.pos:end]...)
			r.pos = end
			return v
		}
		if elem[0] == '{' {
			m := map[string]any{}
			kt := elem[1:2]
			vt := elem[2 : len(elem)-1]
			for r.pos < end {
				r.align(8)
				k := r.value(kt)
				m[fmt.Sprint(k)] = r.value(vt)
			}
			return m
		}
		var out []any
		for r.pos < end {
			out = append(out, r.value(elem))
		}
		return out
	}
	return nil
}

// ---- receiving ----

func (d *dbusConn) readFull(n int) ([]byte, error) {
	for len(d.rbuf) < n {
		buf := make([]byte, 65536)
		oob := make([]byte, 1024)
		m, oobn, _, _, err := d.c.ReadMsgUnix(buf, oob)
		if oobn > 0 {
			if cm, e := syscall.ParseSocketControlMessage(oob[:oobn]); e == nil {
				for _, c := range cm {
					if fds, e := syscall.ParseUnixRights(&c); e == nil {
						d.rfds = append(d.rfds, fds...)
					}
				}
			}
		}
		d.rbuf = append(d.rbuf, buf[:m]...)
		if err != nil && len(d.rbuf) < n {
			return nil, err
		}
	}
	out := d.rbuf[:n:n]
	d.rbuf = d.rbuf[n:]
	return out, nil
}

func (d *dbusConn) readMsg() (*dbusMsg, error) {
	h, err := d.readFull(16)
	if err != nil {
		return nil, err
	}
	if h[0] != 'l' {
		return nil, errors.New("D-Bus message in big-endian byte order is not supported")
	}
	bodyLen := int(binary.LittleEndian.Uint32(h[4:]))
	fieldsLen := int(binary.LittleEndian.Uint32(h[12:]))
	if bodyLen > 1<<27 || fieldsLen > 1<<16 {
		return nil, errors.New("D-Bus message too large")
	}
	pad := (8 - (16+fieldsLen)%8) % 8
	rest, err := d.readFull(fieldsLen + pad + bodyLen)
	if err != nil {
		return nil, err
	}
	m := &dbusMsg{typ: h[1], flags: h[2], serial: binary.LittleEndian.Uint32(h[8:])}
	// fields: the array starts at offset 16, so alignment inside `rest`
	// (which starts at 16) is the same as in the message
	fr := &dbusReader{b: rest[:fieldsLen]}
	nfds := 0
	for fr.pos < fieldsLen {
		fr.align(8)
		if fr.pos >= fieldsLen {
			break
		}
		code := fr.value("y").(byte)
		inner, _ := fr.value("g").(string)
		v := fr.value(inner)
		switch code {
		case 1:
			m.path, _ = v.(string)
		case 2:
			m.iface, _ = v.(string)
		case 3:
			m.member, _ = v.(string)
		case 4:
			m.errNm, _ = v.(string)
		case 5:
			m.reply, _ = v.(uint32)
		case 6:
			m.dest, _ = v.(string)
		case 7:
			m.sender, _ = v.(string)
		case 8:
			m.sig, _ = v.(string)
		case 9:
			n, _ := v.(uint32)
			nfds = int(n)
		}
	}
	m.body = rest[fieldsLen+pad:]
	if nfds > 0 {
		if len(d.rfds) < nfds {
			return nil, errors.New("D-Bus message is missing its file descriptors")
		}
		m.fds = append([]int(nil), d.rfds[:nfds]...)
		d.rfds = d.rfds[nfds:]
	}
	return m, nil
}

func (d *dbusConn) readLoop() {
	for {
		m, err := d.readMsg()
		if err != nil {
			d.fail(err)
			return
		}
		switch m.typ {
		case 2, 3:
			d.mu.Lock()
			ch := d.pending[m.reply]
			delete(d.pending, m.reply)
			d.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		case 4:
			d.mu.Lock()
			hs := append([]func(*dbusMsg){}, d.handlers...)
			d.mu.Unlock()
			for _, h := range hs {
				h(m)
			}
		}
	}
}
