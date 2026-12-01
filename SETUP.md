# Setup with the companion noVNC fork

## Goal
Make the noVNC Files panel work out of the box and give a sane modern way to run the stack.

## Exact flags for the file panel

1. Start x11vnc (example):
```bash
x11vnc -display :0 -forever -shared -rfbport 5900 \
  -localhost   # or drop this if you want direct access
```

2. Start the file server (from this repo or the noVNC one):
```bash
python3 misc/novnc-file-server --port 8080 --token YOUR_SECRET --root /var/tmp/vnc-files
# or
python3 /path/to/noVNC/utils/file_server.py --port 8080 --token YOUR_SECRET --root /var/tmp/vnc-files
```

3. In the noVNC UI Files panel:
- File server URL: `http://HOST:8080`
- Access token: `YOUR_SECRET`

That is the entire integration. No special x11vnc RFB extension is required for the HTTP file panel.

## docker-compose (example)

See `docker-compose.yml` in this branch. It wires:
- x11vnc
- the file server
- websockify / noVNC front-end

## systemd unit (example)

See `x11vnc-novnc.service`. Adjust paths and user.

## Audio / Clipboard reality check
- Audio: still half-assed. Button exists on client, capture + encoding on server does not.
- Clipboard: text is usable, binary/images are not reliable. Fix it properly or stop advertising it as done.
