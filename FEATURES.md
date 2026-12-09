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
