# Features in the `novnc-features` branch

Companion to https://github.com/Ryansjm/noVNC, branch `audio-files-clipboard`.
See SETUP.md.

## Audio
Desktop sound to the browser: x11vnc captures with
`parec` from PulseAudio or PipeWire (`pipewire-pulse`) and sends it using the
QEMU audio extension of RFB.

* Offered only if a test capture starts. This does not prove that your
  applications play to the captured sink.
* Capture is restarted (up to 5 attempts) if it stops, e.g. when the sound
  server restarts.
* The audio is uncompressed PCM, because the extension has no codec: 1.4,
  0.7 or 0.35 Mbit/s, selectable in noVNC's settings.
* Not available with `-threads`.

## Microphone
Browser to desktop, with `-novnc_mic`. It appears as the input device
`novnc_mic` (PulseAudio or PipeWire; needs `pactl` and `pacat`).

* Uncompressed 16 kHz mono (256 kbit/s): fine for speech, not for music. The
  browser's echo cancellation, noise suppression and gain control are
  requested, so steady tones may come through quieter.
* Off until you click the button, and not remembered between connections.
* Treated as input: not available to view-only clients or with `-viewonly`.
* If the network or sound server falls behind, audio is dropped rather than
  queued. End-to-end delay has not been measured.
* Several clients using it at once are mixed together.
* Private protocol extension: it works only between these two branches. Other
  viewers and servers, including QEMU, are not affected.
* Not available with `-threads`.

## Game controllers
Browser to desktop, with `-novnc_gamepad` (Linux, needs `/dev/uinput`
access, see SETUP.md). Each controller with the browser's standard layout
becomes a virtual Xbox 360 style gamepad: 16 buttons, both sticks, both
analog triggers and the directional pad.

* Only changes are sent, one small message each (about 20 bytes).
* If the network falls behind, updates are skipped and the latest state is
  sent with the next change. Delay has not been measured.
* Off until you click the button. Treated as input: not for view-only
  clients, not with `-threads`.
* Rumble (force feedback) and motion sensors are not forwarded.
* Private protocol extension, like the microphone.

## Video (H.264)
With `-novnc_video`, needs `ffmpeg` with libx264 and x11grab. For each
client that turns it on, x11vnc starts one `ffmpeg` that captures the screen
and sends H.264 (Constrained Baseline, key frame every 2 seconds) that noVNC
decodes with WebCodecs.

* Measured: on a full-screen moving test pattern, 9.5 Mbit/s with normal
  updates against 4.0 Mbit/s in video mode (the "Medium" setting).
* Off until you click the button. Costs constant CPU while on, and one frame
  of extra delay. Frames are dropped when the connection falls behind, then
  it waits for the next key frame.
* Not offered (and the reason is logged) with `-scale`, `-clip`, `-id`,
  `-sid`, `-blackout`, `-unixpw`, `-threads`, or when ffmpeg is missing. At
  most 4 at once; the ffmpeg process is stopped when the client leaves.
* Flow control: noVNC reports how much video it has received. x11vnc never
  keeps more than about 3/4 second of video in flight, so a tunnel or proxy
  in the middle cannot pile up a growing delay (without this, a link slower
  than the bit rate gets later and later until it times out or runs out of
  memory). If that limit is hit twice within 10 seconds, the stream restarts
  at a lower bit rate, based on what actually arrived (never below 30% of
  the old rate per step, minimum 200 kbit/s), and the log says so. It does
  not go back up by itself: turn video off and on again, or change the
  quality, to start again at the chosen rate. Older noVNC pages that do not
  send these reports still work, without this protection.
* Private protocol extension, like the microphone.

## Monitors
No flag needed. x11vnc tells noVNC where each monitor is (RandR 1.5
monitors, or Xinerama heads if there are none), and noVNC can show just one
of them. Not offered with `-scale`, `-clip`, `-id` or `-sid`, where the screen
picture no longer matches the X coordinates. With `-novnc_video`, a client
that views one monitor makes ffmpeg capture only that part.
Private protocol extension, like the microphone.

### This window as a monitor (`-novnc_vmonitor`)
With `-novnc_vmonitor` the Monitors panel in noVNC gets "Use this window as a
monitor": **Match window** (the size of the noVNC area of the page, followed
when the window is resized) or a size from a list. x11vnc adds a virtual
monitor to the right of the real ones and noVNC shows just that monitor; move
windows onto it like onto any other screen. It is removed when that viewer
leaves or presses Remove; only one viewer at a time can have it.

It first looks for a RandR output with nothing plugged in (`VIRTUALn` on Intel,
`DUMMYn` on the dummy driver, otherwise a disconnected connector) and gives it a
mode of the right size, so the desktop treats it as a real screen. If there is
none (e.g. proprietary NVIDIA) the X screen is only made larger and a RandR 1.5
monitor named "noVNC" marks the new area: windows can be put there, but the
desktop environment may not use it as a screen. noVNC tells you which one you
got. It turns on `-xrandr`, so x11vnc follows the screen size; it is not
available with `-threads`, scaling or clipping, and needs RandR 1.5 and a
server that allows a screen that large.

## Windows and Wayland: novnc-server
x11vnc is X11 only. `contrib/novnc-server/` is a separate small server in Go that
speaks the same protocol, so the noVNC fork works with it. It has the picture,
mouse, keyboard, text clipboard, password and monitor switching on Windows 10/11
(confirmed working by the owner) and on Wayland compositors based on wlroots
(sway, Hyprland, river, labwc ...; tested on headless sway only). GNOME and KDE
Wayland need a portal route that is not written yet. Video, audio, files and
cursor shape are not there yet. See
`contrib/novnc-server/README.md`.

## Clipboard
Two separate mechanisms:

| | Automatic (VNC) | Files panel (`-novnc_clipboard`) |
|---|---|---|
| Plain Latin-1 text | yes | yes |
| Other Unicode text | no | yes |
| PNG images | no | yes |
| Triggered by | copying | buttons, or pasting an image into the box |

Images are not synced automatically: libvncserver only handles text in the VNC
clipboard. Other binary formats are not supported. Limit: 20 MiB in the panel;
noVNC will not send automatic clipboard messages over 1 MiB.

## Files
HTTP helper (`novnc-file-server`) with a token: list, upload and download in
one flat directory. No subfolders, no overwriting, uploads up to 512 MiB by
default.

## Also
Fence support (lag in noVNC's statistics overlay), Dockerfile and
docker-compose.yml, systemd user units in `contrib/systemd/`.

## Tested
Monitors: a virtual display with two RandR monitors (one 1920x768, one
1024x768 side by side, made with a small helper because Xvfb does not keep
monitors made by `xrandr --setmonitor`), noVNC in Chromium: switching shows the
right colours and size, only the chosen rectangle is requested, the mouse
lands at the right place, local scaling fits, and video captures only that
monitor. Virtual monitor (`-novnc_vmonitor`), tested on Xorg with the dummy driver (real
output path, spare outputs DUMMY1..) and with the monitor-only path forced: create, resize,
remove, cleanup when the viewer disconnects, a second viewer refused, and noVNC in
Chromium (Match window, preset size, Remove, a window on the new monitor visible).
Not tested: real GPU drivers (Intel VIRTUAL1, NVIDIA, AMD), a desktop environment
reacting to the new screen, real multi-monitor hardware or Xinerama with real
offsets (Xvfb's Xinerama heads all sit at 0,0), or other browsers.

Slow links were simulated with a rate-limiting proxy that buffers without
limit: before the flow control, a 4 Mbit/s stream over 2 Mbit/s fell 15 MB
(about a minute) behind in 60 seconds; afterwards the backlog stayed under
about 200 KB. It settled at 1.4 Mbit/s on a 2 Mbit/s link (from the High
preset in two steps) and 0.7 Mbit/s on a 1 Mbit/s link, at 30 fps, and a
fast link was left alone. Not tested: packet loss, or real internet paths.

Video: x11vnc with a raw client (frames decode, colours change with the
screen, resize restarts the stream, the limit of 4, a stuck client does not
block others, no ffmpeg left behind) and noVNC in Chromium (picture, quality
change, off, reconnect). Only Chromium and synthetic screens; no other
browsers, no real network delay. Drag and drop was tested with simulated
drops (real folder drops not). Paste as typing was checked with `xev`. The
PWA was checked with Chromium's installability checks and offline start.

Ubuntu 24.04: the Docker stack (PulseAudio, Chromium), and x11vnc on a virtual
X display with PipeWire 1.0.5. The Docker build used a locally made Ubuntu
base image. Not tested: a physical desktop, Wayland, other browsers, and the
systemd units in a running session.

The microphone was tested with Chromium's simulated microphone playing a test
tone, which arrived on `novnc_mic` with PulseAudio and PipeWire 1.0.5, and in
the Docker stack. It has not been tried with a physical microphone, with real
voice applications, or with other browsers.

The gamepads could not be created for real: the test machine's kernel has no
`/dev/uinput`. They were tested by replacing `/dev/uinput` with a recorder, so
what x11vnc asks the kernel for (button, stick, trigger and directional-pad
codes, device identity, creation and removal) is checked, but no real device,
game, or physical controller was involved. The browser side was tested with
simulated controllers.
