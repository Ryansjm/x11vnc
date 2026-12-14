//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
)

func newBackend(name string) (Backend, error) {
	switch name {
	case "auto", "wayland", "wlroots":
		if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("XDG_SESSION_TYPE") != "wayland" {
			return nil, errors.New("no Wayland session found (WAYLAND_DISPLAY is not set); on X11 use x11vnc")
		}
		return newWaylandBackend()
	}
	return nil, fmt.Errorf("unknown backend %q", name)
}
