# Features in the `novnc-features` branch

Companion to https://github.com/Ryansjm/noVNC, branch `audio-files-clipboard`.
See SETUP.md.

## Audio
Working, from the desktop to the browser (no microphone). x11vnc captures with
`parec` from PulseAudio or PipeWire (`pipewire-pulse`) and sends it using the
QEMU audio extension of RFB.

* Offered only if a test capture starts. This does not prove that your
  applications play to the captured sink.
* Capture is restarted (up to 5 attempts) if it stops, e.g. when the sound
  server restarts.
* The audio is uncompressed PCM, because the extension has no codec: 1.4,
  0.7 or 0.35 Mbit/s, selectable in noVNC's settings.
* Not available with `-threads`.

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
