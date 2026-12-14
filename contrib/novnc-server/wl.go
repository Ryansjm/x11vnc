//go:build linux

package main

// A small Wayland client: just the wire protocol, written for the few
// requests this program needs.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var host = binary.NativeEndian

type wlHandler func(op uint16, r *wlReader)

type wlConn struct {
	conn *net.UnixConn
	wmu  sync.Mutex // writing
	omu  sync.Mutex // the fields below
	next uint32
	objs map[uint32]wlHandler
	fds  []int

	registry uint32
	dead     chan struct{}
	err      error
}

type wlReader struct {
	b []byte
	c *wlConn
}

func (r *wlReader) u32() uint32 {
	if len(r.b) < 4 {
		return 0
	}
	v := host.Uint32(r.b)
	r.b = r.b[4:]
	return v
}
func (r *wlReader) i32() int32 { return int32(r.u32()) }
func (r *wlReader) str() string {
	n := int(r.u32())
	if n <= 0 || n > len(r.b) {
		return ""
	}
	s := string(r.b[:n-1])
	r.b = r.b[(n+3)&^3:]
	return s
}

type wlWriter struct{ b []byte }

func (w *wlWriter) u32(v uint32) *wlWriter { w.b = host.AppendUint32(w.b, v); return w }
func (w *wlWriter) i32(v int32) *wlWriter  { return w.u32(uint32(v)) }
func (w *wlWriter) fixed(f float64) *wlWriter {
	return w.i32(int32(math.Round(f * 256)))
}
func (w *wlWriter) str(s string) *wlWriter {
	w.u32(uint32(len(s) + 1))
	w.b = append(w.b, s...)
	w.b = append(w.b, 0)
	for len(w.b)%4 != 0 {
		w.b = append(w.b, 0)
	}
	return w
}

func wlConnect() (*wlConn, error) {
	name := os.Getenv("WAYLAND_DISPLAY")
	if name == "" {
		name = "wayland-0"
	}
	path := name
	if !filepath.IsAbs(name) {
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			return nil, errors.New("XDG_RUNTIME_DIR is not set")
		}
		path = filepath.Join(dir, name)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	c := &wlConn{conn: conn, next: 2, dead: make(chan struct{}), objs: map[uint32]wlHandler{}}
	c.objs[1] = c.displayEvent
	go c.readLoop()
	return c, nil
}

func (c *wlConn) fail(err error) {
	c.omu.Lock()
	defer c.omu.Unlock()
	if c.err == nil {
		c.err = err
		close(c.dead)
	}
}

func (c *wlConn) displayEvent(op uint16, r *wlReader) {
	switch op {
	case 0:
		obj, code, msg := r.u32(), r.u32(), r.str()
		c.fail(fmt.Errorf("wayland error on object %d (code %d): %s", obj, code, msg))
	case 1:
		c.forget(r.u32())
	}
}

func (c *wlConn) readLoop() {
	var acc []byte
	buf := make([]byte, 64<<10)
	oob := make([]byte, 1024)
	for {
		n, oobn, _, _, err := c.conn.ReadMsgUnix(buf, oob)
		if err != nil {
			c.fail(err)
			return
		}
		if oobn > 0 {
			if msgs, err := syscall.ParseSocketControlMessage(oob[:oobn]); err == nil {
				for _, m := range msgs {
					if fds, err := syscall.ParseUnixRights(&m); err == nil {
						c.omu.Lock()
						c.fds = append(c.fds, fds...)
						c.omu.Unlock()
					}
				}
			}
		}
		acc = append(acc, buf[:n]...)
		for len(acc) >= 8 {
			id := host.Uint32(acc)
			size := int(host.Uint32(acc[4:]) >> 16)
			op := uint16(host.Uint32(acc[4:]))
			if size < 8 || size > len(acc) {
				break
			}
			payload := append([]byte(nil), acc[8:size]...)
			acc = acc[size:]
			c.omu.Lock()
			h := c.objs[id]
			c.omu.Unlock()
			if h != nil {
				h(op, &wlReader{b: payload, c: c})
			}
		}
		// file descriptors we did not ask for
		c.omu.Lock()
		for _, fd := range c.fds {
			syscall.Close(fd)
		}
		c.fds = nil
		c.omu.Unlock()
	}
}

func (c *wlConn) send(id uint32, op uint16, w *wlWriter, fds ...int) {
	var args []byte
	if w != nil {
		args = w.b
	}
	msg := make([]byte, 8+len(args))
	host.PutUint32(msg, id)
	host.PutUint32(msg[4:], uint32(len(msg))<<16|uint32(op))
	copy(msg[8:], args)
	if os.Getenv("WLDEBUG") != "" {
		log.Printf("-> %d.%d %x fds=%d", id, op, args, len(fds))
	}
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.write(msg, oob)
}

func (c *wlConn) write(msg, oob []byte) {
	if _, _, err := c.conn.WriteMsgUnix(msg, oob, nil); err != nil {
		// the compositor usually says why in an error event; let that win
		go func() { time.Sleep(300 * time.Millisecond); c.fail(err) }()
	}
}

func (c *wlConn) newObj(h wlHandler) uint32 {
	c.omu.Lock()
	defer c.omu.Unlock()
	id := c.next
	c.next++
	c.objs[id] = h
	return id
}

func (c *wlConn) forget(id uint32) {
	c.omu.Lock()
	delete(c.objs, id)
	c.omu.Unlock()
}

// roundtrip waits until the compositor has handled everything sent so far
func (c *wlConn) roundtrip() error {
	done := make(chan struct{})
	cb := c.create(func(op uint16, r *wlReader) { close(done) }, 1, 0,
		func(id uint32) *wlWriter { return (&wlWriter{}).u32(id) })
	select {
	case <-done:
		c.forget(cb)
		return nil
	case <-c.dead:
		return c.err
	case <-time.After(5 * time.Second):
		return errors.New("the compositor does not answer")
	}
}

type wlGlobal struct {
	name    uint32
	iface   string
	version uint32
}

// onGlobal is called for every global, now and when new ones appear;
// onRemove when one goes away.
func (c *wlConn) startRegistry(onGlobal func(g wlGlobal), onRemove func(name uint32)) error {
	c.registry = c.create(func(op uint16, r *wlReader) {
		switch op {
		case 0:
			g := wlGlobal{name: r.u32(), iface: r.str(), version: r.u32()}
			onGlobal(g)
		case 1:
			onRemove(r.u32())
		}
	}, 1, 1, func(id uint32) *wlWriter { c.registry = id; return (&wlWriter{}).u32(id) })
	return c.roundtrip()
}

// bind gets an object for a global, at the highest version both sides have
func (c *wlConn) bind(g wlGlobal, ours uint32, h wlHandler) uint32 {
	v := g.version
	if ours < v {
		v = ours
	}
	return c.create(h, c.registry, 0, func(id uint32) *wlWriter {
		return (&wlWriter{}).u32(g.name).str(g.iface).u32(v).u32(id)
	})
}

// shared memory: a file in the runtime directory, deleted at once
type shmFile struct {
	fd   int
	data []byte
}

func newShmFile(size int) (*shmFile, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	f, err := os.CreateTemp(dir, "novnc-shm-")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name())
	if err := f.Truncate(int64(size)); err != nil {
		f.Close()
		return nil, err
	}
	fd, err := syscall.Dup(int(f.Fd()))
	f.Close()
	if err != nil {
		return nil, err
	}
	data, err := syscall.Mmap(fd, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		syscall.Close(fd)
		return nil, err
	}
	return &shmFile{fd: fd, data: data}, nil
}

func (s *shmFile) free() {
	syscall.Munmap(s.data)
	syscall.Close(s.fd)
}

func wlLog(format string, a ...any) { log.Printf("wayland: "+format, a...) }

// create allocates an object id and sends the request that creates it as one
// step: the compositor insists that new ids arrive in order, and several
// goroutines create objects.
func (c *wlConn) create(h wlHandler, obj uint32, op uint16, args func(id uint32) *wlWriter, fds ...int) uint32 {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	id := c.newObj(h)
	w := args(id)
	msg := make([]byte, 8+len(w.b))
	host.PutUint32(msg, obj)
	host.PutUint32(msg[4:], uint32(len(msg))<<16|uint32(op))
	copy(msg[8:], w.b)
	if os.Getenv("WLDEBUG") != "" {
		log.Printf("-> %d.%d %x fds=%d (new %d)", obj, op, w.b, len(fds), id)
	}
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	c.write(msg, oob)
	return id
}
