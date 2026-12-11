package main

import (
	"sync"
	"time"
)

// capturer shares one capture between all clients.
type capturer struct {
	be   Backend
	mu   sync.Mutex
	last *Frame
	at   time.Time
	err  error
}

// get returns a frame that is at most maxAge old.
func (c *capturer) get(maxAge time.Duration) (*Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last != nil && time.Since(c.at) < maxAge {
		return c.last, nil
	}
	f, err := c.be.Grab()
	if err != nil {
		c.err = err
		return nil, err
	}
	c.last, c.at, c.err = f, time.Now(), nil
	return f, nil
}
