# novnc-server

A small VNC server written in Go for systems that x11vnc does not run on. It
is meant to go with the noVNC fork (branch `audio-files-clipboard`): the
browser side already knows how to talk to it. It has a Windows 10/11 backend
and a Wayland backend for wlroots compositors (see "Wayland" below).

It needs nothing but the Go compiler (1.22 or newer), and only the standard
library is used.

## Build

    # on Windows
    go build -ldflags "-s -w" -o novnc-server.exe .

    # or on any system, for 64 bit Windows (also arm64)
    GOOS=windows GOARCH=amd64 go build -ldflags "-s -w" -o novnc-server.exe .

## Run (Windows)

    set NOVNC_SERVER_PASSWORD=choose-something
    novnc-server.exe -listen 127.0.0.1:5900

Then connect noVNC to it through websockify, as with x11vnc:

    websockify --web /path/to/noVNC 6080 127.0.0.1:5900

Options: `-listen`, `-password-file FILE` (first line, or the environment
variable `NOVNC_SERVER_PASSWORD`), `-fps N` (default 30), `-name`, `-raw`
(raw pixels only, to find problems), `-allow-no-password`, and
`-backend fake` (a test picture, on any system).

* It listens on this computer only by default. It will not listen on any other
  address without a password unless you say `-allow-no-password`.
* VNC passwords use a weak scheme (8 characters, DES). Do not put the port on
  the internet: keep it on localhost and reach it through websockify behind
  TLS, an SSH tunnel or a VPN.
* Run it as **your own user, in your own session** (a shortcut in the Startup
  folder, or a scheduled task "at log on"). A Windows *service* runs in another
  session and sees no desktop.

## What works in stage 1

| | |
|---|---|
| Picture | the whole desktop (all monitors), changes only; PNG for text and flat areas, JPEG for photographs (quality setting of noVNC is used), raw as a fallback |
| Mouse | move, three buttons, back button, wheel (also sideways) |
| Keyboard | letters and symbols by the layout of the remote computer, other characters as Unicode, function, arrow, keypad, Windows and AltGr keys. Keys are released when the browser leaves |
| Clipboard | text both ways (noVNC's plain text clipboard: Latin-1 only, anything else becomes `?`) |
| Monitors | the Monitors button of the noVNC fork lists them and shows one |
| Password | VNC password, failed tries wait one second |
| Resize | when the resolution changes, the browser follows |

## Not there yet

These are planned as the next stages. noVNC hides the buttons for features that
the server does not offer.

* Remote cursor shape (the browser shows its own pointer)
* Video mode (H.264) through ffmpeg's `gdigrab`
* Audio, file transfer, microphone, gamepad
* Images in the clipboard, text with other characters than Latin-1
* The secure desktop: the lock screen and UAC prompts cannot be captured by a
  program in your session. The last picture stays on screen then.
* Speed: the desktop is captured with GDI (`BitBlt`) on each update. That is
  fine for ordinary work, but slower than the Desktop Duplication API and it
  does not capture protected video. Expect 15 to 30 frames a second at 1080p.
* Windows 32 bit (only amd64 and arm64)

## How it was tested

* The shared core (protocol, password login, encodings, update logic, input,
  clipboard, monitor list) against a fake display with noVNC in Chromium:
  picture changes, PNG, JPEG and raw updates, login with the right and a wrong
  password, mouse and keys arrive, monitor switching. `go test` covers the
  login calculation (against openssl), the update rectangles and the pixel
  formats.
* The Windows backend is **compiled** for amd64 and arm64 and checked with
  `go vet`, and I went through the Windows structures and calls by hand, but
  it has **not been run**: there was no Windows machine, and Wine does not
  start in the test environment. Expect to find problems on the first real
  run, and please report them with the program's output.

## Layout

    main.go            options, listening
    client.go          the VNC protocol for one client
    encode.go          finding changes, PNG / JPEG / raw
    capture.go         one capture shared by all clients
    backend.go         what a system has to provide
    backend_windows.go Windows: GDI capture, SendInput, clipboard, monitors
    backend_wayland_linux.go  Wayland (wlroots): screencopy, virtual input, wl-clipboard
    wl.go              minimal Wayland wire-protocol client (no cgo, no libraries)
    backend_fake.go    test picture (any system)

## Wayland

Run it inside the Wayland session (`WAYLAND_DISPLAY` and `XDG_RUNTIME_DIR` set):

    novnc-server -backend wayland -listen 127.0.0.1:5900 -password-file pw.txt

It talks to the compositor directly and needs these protocols, which sway,
Hyprland, river, labwc, Wayfire, niri and other wlroots-based compositors have:
`wlr-screencopy` (picture), `zwlr_virtual_pointer` (mouse),
`zwp_virtual_keyboard` (keyboard), plus optional `xdg-output` (monitor layout).
The text clipboard needs `wl-clipboard` (`wl-copy`, `wl-paste`) installed.
Every monitor is captured and placed side by side as the compositor lays them
out, so the monitor switcher works and monitors that are plugged in or removed
show up while connected.

**KDE and GNOME (experimental, untested):** they do not offer these protocols,
so there is a second backend, `-backend portal` (`auto` falls back to it). It
asks the xdg-desktop-portal for screen sharing and remote input (the desktop
shows an allow dialog the first time; the permission is remembered in
`~/.config/novnc-server/portal-token`), reads the PipeWire stream with
`gst-launch-1.0` (needs the GStreamer PipeWire plugin) and uses `wl-clipboard`
for text. It has a small built-in D-Bus client (`dbus_linux.go`). **It has not
yet run against KDE or GNOME**: only the D-Bus client is tested. On Plasma X11
sessions use x11vnc instead. Fractional or mixed scaling is only
approximated (outputs are placed by the largest scale). The server refuses at
start-up with a clear message when a protocol is missing.

**Tested:** sway 1.9 headless with two outputs (1280x720 and 800x600) and a
Chromium noVNC client plus a raw RFB client: picture of both outputs, monitor
list and views, pointer position on each output (exact), left/middle/right/side
buttons, wheel, typed text, Shift/Ctrl, accented, Greek and euro characters
(checked with `wev`), clipboard both ways (UTF-8), output hot-plug and unplug.
**Not tested:** Hyprland, river and other compositors, a real GPU/monitor,
scaled outputs, key repeat under load.
