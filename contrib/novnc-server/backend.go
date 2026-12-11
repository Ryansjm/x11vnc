package main

// Frame is a picture of the whole desktop: 32 bit pixels, blue first
// (B, G, R, unused), W*4 bytes per row. A frame is never changed once it has
// been returned, so it can be kept and compared with the next one.
type Frame struct {
	W, H int
	Pix  []byte
}

// Monitor is one display, in the coordinates of the frame.
type Monitor struct {
	X, Y, W, H int
	Name       string
}

// Backend is what differs between systems: where the picture comes from and
// where input and the clipboard go.
type Backend interface {
	// Grab captures the whole desktop.
	Grab() (*Frame, error)
	Monitors() []Monitor
	// Key and Pointer use X11 keysyms and frame coordinates, like VNC.
	Key(keysym uint32, down bool)
	Pointer(x, y int, buttons uint8)
	// Clipboard returns the text on the clipboard and a number that changes
	// when something else is copied.
	Clipboard() (string, uint64)
	SetClipboard(text string)
	// ReleaseAll lets go of keys and buttons that are still held down.
	ReleaseAll()
	Close()
}
