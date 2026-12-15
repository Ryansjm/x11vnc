//go:build linux

package main

import (
	"bufio"
	"context"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// wlClipboard is the text clipboard of a Wayland session, through the
// wl-clipboard tools. Shared by the wlroots and the portal backends.
type wlClipboard struct {
	cmu      sync.Mutex
	cseq     atomic.Uint64
	cread    uint64
	ctext    string
	haveClip bool
}

func (b *wlClipboard) startClipboard() {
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

func (b *wlClipboard) Clipboard() (string, uint64) {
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

func (b *wlClipboard) SetClipboard(text string) {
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
