# Enhanced Features (this fork / novnc-features branch)

This branch exists to make x11vnc play nicer with the companion noVNC fork (audio-files-clipboard branch).

## File server helper
- `misc/novnc-file-server` (same code as noVNC `utils/file_server.py`)
- Simple token-auth HTTP file server for the noVNC Files panel
- Not a full UltraVNC-style file transfer; it is a practical HTTP side-channel

## Audio
- **Not finished.** Real PulseAudio / PipeWire capture + RFB audio encoding is still missing.
- Do not claim full audio support. The noVNC side has a button; the server side does not yet feed it properly.

## Clipboard
- Text clipboard works about as well as upstream.
- Binary / image clipboard remains flaky. Same problems as stock x11vnc + most VNC clients.

## Packaging / modern usage
- See `SETUP.md` and `docker-compose.yml` for a container-friendly stack.
- Basic systemd unit example included.
- Wayland notes: x11vnc is still X11-centric. For Wayland you need XWayland or a different approach (wayvnc etc.). This fork does not magically fix that.
