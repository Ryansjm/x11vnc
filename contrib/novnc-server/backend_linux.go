//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
)

func newBackend(name string) (Backend, error) {
	switch name {
	case "auto", "wayland", "wlroots", "portal", "kde", "gnome":
		if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("XDG_SESSION_TYPE") != "wayland" {
			return nil, errors.New("no Wayland session found (WAYLAND_DISPLAY is not set); on X11 use x11vnc")
		}
		switch name {
		case "portal", "kde", "gnome":
			return newPortalBackend()
		}
		b, err := newWaylandBackend()
		if err != nil && name == "auto" && errors.Is(err, errNoScreencopy) {
			wlLog("%v; using the desktop portal instead", err)
			return newPortalBackend()
		}
		return b, err
	}
	return nil, fmt.Errorf("unknown backend %q", name)
}
