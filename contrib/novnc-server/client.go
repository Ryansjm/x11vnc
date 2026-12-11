package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

const (
	maxCutText = 1 << 20

	monSubtype = 80
	monMax     = 16
	monName    = 24
)

type server struct {
	be       Backend
	cap      *capturer
	password string
	name     string
	fps      int
	raw      bool
}

type client struct {
	s    *server
	conn net.Conn
	addr string
	r    *bufio.Reader

	wmu sync.Mutex // one writer at a time
	w   *bufio.Writer

	mu          sync.Mutex // the fields below
	pf          pixfmt
	encs        map[int32]bool
	quality     int
	haveReq     bool
	incremental bool
	req         rect
	fbW, fbH    int
	shadow      []byte
	announced   bool
	lastClip    string
	clipSeq     uint64

	kick chan struct{}
	done chan struct{}
	once sync.Once
}

func (c *client) close() {
	c.once.Do(func() {
		close(c.done)
		c.conn.Close()
	})
}

func (s *server) serve(conn net.Conn) {
	c := &client{
		s: s, conn: conn, addr: conn.RemoteAddr().String(),
		r: bufio.NewReaderSize(conn, 64<<10), w: bufio.NewWriterSize(conn, 256<<10),
		pf: defaultFormat(), encs: map[int32]bool{}, quality: -1,
		kick: make(chan struct{}, 1), done: make(chan struct{}),
	}
	defer c.close()
	log.Printf("connection from %s", c.addr)
	if err := c.handshake(); err != nil {
		log.Printf("%s: %v", c.addr, err)
		return
	}
	log.Printf("%s: connected (%dx%d)", c.addr, c.fbW, c.fbH)
	go func() {
		err := c.readLoop()
		if err != nil && !errors.Is(err, io.EOF) {
			select {
			case <-c.done:
			default:
				log.Printf("%s: %v", c.addr, err)
			}
		}
		c.close()
	}()
	c.writeLoop()
	s.be.ReleaseAll()
	log.Printf("%s: gone", c.addr)
}

func (c *client) handshake() error {
	c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	defer c.conn.SetDeadline(time.Time{})
	if _, err := c.conn.Write([]byte("RFB 003.008\n")); err != nil {
		return err
	}
	ver := make([]byte, 12)
	if _, err := io.ReadFull(c.r, ver); err != nil {
		return err
	}
	minor := 0
	switch string(ver) {
	case "RFB 003.008\n":
		minor = 8
	case "RFB 003.007\n":
		minor = 7
	default:
		return fmt.Errorf("unsupported protocol version %q", string(ver[:11]))
	}
	secType := byte(1)
	if c.s.password != "" {
		secType = 2
	}
	if _, err := c.conn.Write([]byte{1, secType}); err != nil {
		return err
	}
	var chosen [1]byte
	if _, err := io.ReadFull(c.r, chosen[:]); err != nil {
		return err
	}
	if chosen[0] != secType {
		return errors.New("security type not offered")
	}
	if secType == 2 {
		challenge := make([]byte, 16)
		rand.Read(challenge)
		if _, err := c.conn.Write(challenge); err != nil {
			return err
		}
		resp := make([]byte, 16)
		if _, err := io.ReadFull(c.r, resp); err != nil {
			return err
		}
		want, err := vncEncrypt(c.s.password, challenge)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(resp, want) != 1 {
			time.Sleep(time.Second) // slows guessing down
			msg := "Authentication failed"
			out := []byte{0, 0, 0, 1, 0, 0, 0, byte(len(msg))}
			c.conn.Write(append(out, msg...))
			return errors.New("wrong password")
		}
	}
	if secType == 2 || minor >= 8 {
		if _, err := c.conn.Write([]byte{0, 0, 0, 0}); err != nil {
			return err
		}
	}
	var shared [1]byte
	if _, err := io.ReadFull(c.r, shared[:]); err != nil {
		return err
	}
	f, err := c.s.cap.get(0)
	if err != nil {
		return fmt.Errorf("cannot capture the screen: %w", err)
	}
	c.fbW, c.fbH = f.W, f.H
	c.shadow = make([]byte, f.W*f.H*4)
	init := make([]byte, 0, 24+len(c.s.name))
	init = binary.BigEndian.AppendUint16(init, uint16(f.W))
	init = binary.BigEndian.AppendUint16(init, uint16(f.H))
	init = append(init, c.pf.bytes()...)
	init = binary.BigEndian.AppendUint32(init, uint32(len(c.s.name)))
	init = append(init, c.s.name...)
	_, err = c.conn.Write(init)
	return err
}

func (c *client) read(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(c.r, b)
	return b, err
}

func (c *client) readLoop() error {
	for {
		t, err := c.r.ReadByte()
		if err != nil {
			return err
		}
		switch t {
		case 0: // SetPixelFormat
			b, err := c.read(19)
			if err != nil {
				return err
			}
			p, ok := parseFormat(b[3:])
			if !ok {
				return errors.New("unsupported pixel format")
			}
			c.mu.Lock()
			c.pf = p
			c.mu.Unlock()
		case 2: // SetEncodings
			b, err := c.read(3)
			if err != nil {
				return err
			}
			n := int(binary.BigEndian.Uint16(b[1:]))
			list, err := c.read(n * 4)
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.encs = map[int32]bool{}
			c.quality = -1
			for i := 0; i < n; i++ {
				e := int32(binary.BigEndian.Uint32(list[i*4:]))
				c.encs[e] = true
				if e >= encQuality0 && e <= encQuality0+9 {
					c.quality = int(e - encQuality0)
				}
			}
			c.mu.Unlock()
			c.wake()
		case 3: // FramebufferUpdateRequest
			b, err := c.read(9)
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.haveReq = true
			c.incremental = b[0] != 0
			c.req = rect{
				int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:])),
				int(binary.BigEndian.Uint16(b[5:])), int(binary.BigEndian.Uint16(b[7:])),
			}
			c.mu.Unlock()
			c.wake()
		case 4: // KeyEvent
			b, err := c.read(7)
			if err != nil {
				return err
			}
			c.s.be.Key(binary.BigEndian.Uint32(b[3:]), b[0] != 0)
		case 5: // PointerEvent
			b, err := c.read(5)
			if err != nil {
				return err
			}
			c.s.be.Pointer(int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:])), b[0])
		case 6: // ClientCutText
			b, err := c.read(7)
			if err != nil {
				return err
			}
			n := binary.BigEndian.Uint32(b[3:])
			if n > maxCutText {
				return errors.New("clipboard text too long")
			}
			text, err := c.read(int(n))
			if err != nil {
				return err
			}
			c.setClipboard(latin1ToString(text))
		case 251: // SetDesktopSize: not offered, so only skipped
			b, err := c.read(7)
			if err != nil {
				return err
			}
			if _, err := c.read(int(b[5]) * 16); err != nil {
				return err
			}
		case 255: // our own messages
			sub, err := c.r.ReadByte()
			if err != nil {
				return err
			}
			if sub != monSubtype {
				return fmt.Errorf("unknown extension message %d", sub)
			}
			b, err := c.read(2)
			if err != nil {
				return err
			}
			c.mu.Lock()
			ok := c.encs[encNoVNCMon]
			c.mu.Unlock()
			if !ok || binary.BigEndian.Uint16(b) != 0 {
				return errors.New("unexpected monitor message")
			}
			c.sendMonitors()
		default:
			return fmt.Errorf("unknown message type %d", t)
		}
	}
}

func (c *client) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func latin1ToString(b []byte) string {
	r := make([]rune, len(b))
	for i, v := range b {
		r[i] = rune(v)
	}
	return string(r)
}

func stringToLatin1(s string) []byte {
	var out []byte
	for _, r := range s {
		if r > 255 {
			r = '?'
		}
		out = append(out, byte(r))
	}
	return out
}

func (c *client) setClipboard(text string) {
	c.mu.Lock()
	c.lastClip = text
	c.mu.Unlock()
	c.s.be.SetClipboard(text)
	// do not send it back
	_, seq := c.s.be.Clipboard()
	c.mu.Lock()
	c.clipSeq = seq
	c.mu.Unlock()
}

func (c *client) write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
	if _, err := c.w.Write(b); err != nil {
		return err
	}
	return c.w.Flush()
}

func (c *client) sendMonitors() {
	mons := c.s.be.Monitors()
	if len(mons) > monMax {
		mons = mons[:monMax]
	}
	var b bytes.Buffer
	b.Write([]byte{255, monSubtype, 0, 1, byte(len(mons))})
	for _, m := range mons {
		var e [8 + monName]byte
		binary.BigEndian.PutUint16(e[0:], uint16(m.X))
		binary.BigEndian.PutUint16(e[2:], uint16(m.Y))
		binary.BigEndian.PutUint16(e[4:], uint16(m.W))
		binary.BigEndian.PutUint16(e[6:], uint16(m.H))
		copy(e[8:monName+7], m.Name)
		b.Write(e[:])
	}
	if err := c.write(b.Bytes()); err != nil {
		c.close()
	}
}

// pollClipboard sends the clipboard to the client when it has changed
func (c *client) pollClipboard() {
	text, seq := c.s.be.Clipboard()
	c.mu.Lock()
	if seq == c.clipSeq {
		c.mu.Unlock()
		return
	}
	c.clipSeq = seq
	same := text == c.lastClip
	c.lastClip = text
	c.mu.Unlock()
	data := stringToLatin1(text)
	if same || len(data) == 0 || len(data) > maxCutText {
		return
	}
	msg := []byte{3, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(msg[4:], uint32(len(data)))
	if err := c.write(append(msg, data...)); err != nil {
		c.close()
	}
}

func (c *client) writeLoop() {
	interval := time.Second / time.Duration(c.s.fps)
	var last time.Time
	for {
		select {
		case <-c.done:
			return
		case <-c.kick:
		case <-time.After(10 * time.Millisecond):
		}
		c.pollClipboard()

		c.mu.Lock()
		have, inc, req := c.haveReq, c.incremental, c.req
		pf, tight, tightPNG, quality := c.pf, c.encs[encTight] && !c.s.raw, c.encs[encTightPNG], c.quality
		wantMon, announced := c.encs[encNoVNCMon], c.announced
		canResize := c.encs[encDesktop]
		c.mu.Unlock()
		if !have || time.Since(last) < interval {
			continue
		}
		f, err := c.s.cap.get(interval / 2)
		if err != nil {
			log.Printf("%s: %v", c.addr, err)
			c.close()
			return
		}
		if f.W != c.fbW || f.H != c.fbH {
			if !canResize {
				continue
			}
			var b bytes.Buffer
			b.Write([]byte{0, 0, 0, 1})
			putRectHeader(&b, rect{0, 0, f.W, f.H}, encDesktop)
			if c.write(b.Bytes()) != nil {
				c.close()
				return
			}
			c.mu.Lock()
			c.fbW, c.fbH = f.W, f.H
			c.shadow = make([]byte, f.W*f.H*4)
			c.mu.Unlock()
			last = time.Now()
			continue
		}
		var rects []rect
		if inc {
			rects = dirtyRects(f, c.shadow, req)
		} else if r := req.clip(f.W, f.H); !r.empty() {
			rects = splitRects([]rect{r})
		}
		announce := wantMon && !announced
		if len(rects) == 0 && !announce {
			continue
		}
		var b bytes.Buffer
		n := len(rects)
		if announce {
			n++
		}
		b.Write([]byte{0, 0, byte(n >> 8), byte(n)})
		if announce {
			// an empty rectangle tells noVNC that monitors can be listed
			putRectHeader(&b, rect{}, encNoVNCMon)
		}
		for _, r := range rects {
			encodeRect(&b, f, r, pf, tight, tightPNG, quality)
			remember(f, c.shadow, r)
		}
		if err := c.write(b.Bytes()); err != nil {
			c.close()
			return
		}
		c.mu.Lock()
		c.haveReq = false
		c.announced = c.announced || announce
		c.mu.Unlock()
		last = time.Now()
	}
}
