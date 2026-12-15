# Setup: x11vnc + noVNC

Use these two branches together:

| Repository | Branch |
|---|---|
| https://github.com/Ryansjm/x11vnc | `novnc-features` |
| https://github.com/Ryansjm/noVNC | `audio-files-clipboard` |

| Port | What | Started by |
|---|---|---|
| 5900 | VNC | x11vnc |
| 6080 | noVNC pages and WebSocket bridge | `novnc_proxy` / websockify |
| 6081 | files and clipboard | `novnc-file-server` |

## A. Virtual desktop in Docker

This is a new, empty Linux desktop. It does **not** show your host's screen.

    export VNC_PASSWORD='choose-one'              # only 8 characters count
    export NOVNC_FILE_TOKEN=$(openssl rand -hex 24)
    echo "$NOVNC_FILE_TOKEN"
    docker compose up --build

The microphone is enabled in this desktop: click its button in noVNC, and
applications inside the container receive it as their default input.

Open http://localhost:6080/vnc.html and enter the VNC password. In the Files
panel the URL is already filled in; paste the token. Transferred files are in
`/shared` inside the desktop (a Docker volume; `docker compose cp` copies from
it). `docker compose down -v` deletes that volume.

Ports are published on the host's localhost only. The image build downloads
the noVNC branch from GitHub.

## B. Share your real X11 desktop

    sudo apt install build-essential autoconf automake pkg-config \
      libvncserver-dev libx11-dev libxtst-dev libxext-dev libxdamage-dev \
      libxfixes-dev libxrandr-dev libxinerama-dev libxi-dev libssl-dev \
      pulseaudio-utils xclip websockify python3
    autoreconf -fi && ./configure && make
    sudo make install        # installs x11vnc and novnc-file-server

    mkdir -p ~/.vnc ~/shared
    x11vnc -storepasswd ~/.vnc/passwd
    x11vnc -display :0 -localhost -rfbport 5900 -rfbauth ~/.vnc/passwd \
      -forever -shared \
      -novnc_audio -novnc_files ~/shared -novnc_clipboard

In another terminal, in your noVNC checkout:

    ./utils/novnc_proxy --vnc localhost:5900 --listen localhost:6080

Open http://localhost:6080/vnc.html. Open the Files panel and paste the access
token that x11vnc printed.

Run x11vnc as your desktop user, not with `sudo`, or it cannot reach your
sound server.

### The flags

| Flag | Effect |
|---|---|
| `-novnc_audio` | offers desktop audio, if capture works |
| `-novnc_gamepad` | lets noVNC present your game controllers as virtual gamepads (off unless given; needs `/dev/uinput`, see below) |
| `-novnc_vmonitor` | lets a noVNC window be used as one more monitor (adds a virtual RandR screen to the right of the real ones; turns on `-xrandr`) |
| `-novnc_video` | lets noVNC switch to an H.264 video stream (off unless given; needs `ffmpeg` with libx264 and x11grab) |
| `-novnc_mic` | lets noVNC send your microphone to the desktop (off unless given) |
| `-novnc_files DIR` | starts the helper, sharing DIR (needed for the Files panel) |
| `-novnc_clipboard` | lets the helper use the clipboard (Unicode text, PNG images) |
| `-novnc_files_origin URL` | needed if you open noVNC from anything other than port 6080 on `localhost` or `127.0.0.1` |
| `-novnc_files_helper PATH` | needed if the helper is not in `PATH` |
| `-novnc_files_listen ADDR` | helper listen address, default `127.0.0.1` |
| `-novnc_audio_source NAME` | capture something other than `@DEFAULT_MONITOR@` |

The helper has no `--token` or `--root` options. The directory is a plain
argument and the token comes from `NOVNC_FILE_TOKEN` (random if unset), which
keeps it out of the process list. To run it by hand, for example next to
another VNC server:

    NOVNC_FILE_TOKEN=... novnc-file-server --clipboard ~/shared

### Microphone

Add `-novnc_mic` to the x11vnc command, connect, and click the microphone
button in noVNC's control bar. The button only appears if the server offers
the feature, and the microphone is off each time you connect.

On the remote desktop it is an input device called `novnc_mic` (shown as
"noVNC-microphone" in some applications). Select it in the application, or
make it the default:

    pactl set-default-source novnc_mic

To check that sound arrives, record a few seconds while speaking:

    timeout 5 parec -d novnc_mic --file-format=wav test.wav

* Browsers allow microphone access only over HTTPS or on `localhost`. The SSH
  tunnel below counts as `localhost`; plain `http://some-other-host` does not.
* While the device exists, some desktops may pick it as the default input
  instead of your real microphone. Check your sound settings.
* x11vnc creates the device when a noVNC client that may use it connects, and
  removes it when it exits normally or is stopped with Ctrl-C or SIGTERM.
  After `kill -9` or a crash it stays until the sound server restarts; it is
  reused by the next run.
* It is not offered if its internal sink `novnc_mic_sink` would be your
  default output, for example on a machine with no other sound output. Create
  another sink and make it the default:
  `pactl load-module module-null-sink sink_name=vnc` and
  `pactl set-default-sink vnc`.

### Game controllers

Add `-novnc_gamepad` to the x11vnc command, connect, click the gamepad button
in noVNC's control bar, then press a button on your controller (browsers only
show a controller after a first button press). Each controller becomes a
virtual Xbox 360 style gamepad (`noVNC Gamepad 1` and so on, up to 4 per
connection and 8 in total) while it is plugged in and forwarding is on.

* **Linux only**, and the user running x11vnc needs write access to
  `/dev/uinput`. That is normally `root`-only. A rule such as
  `KERNEL=="uinput", GROUP="input", MODE="0660"` in
  `/etc/udev/rules.d/99-uinput.rules`, plus adding the user to the `input`
  group (log in again), does it. If the device cannot be opened, x11vnc logs
  why and the button does not appear.
* **Be aware of what that permission is.** Anyone who can write to
  `/dev/uinput` can create virtual keyboards and mice for the whole computer,
  not only gamepads. Grant it only to accounts that already control the
  desktop. The virtual gamepads are visible to every program on the machine.
* Only controllers with the browser's "standard" layout are used. Others are
  ignored, with a message.
* Games must be running on the machine where x11vnc runs. Some read
  controllers through Steam Input or SDL, which should see these as ordinary
  Xbox 360 controllers. Check `ls /dev/input/js*` or `evtest`.
* Forwarding is off until you click the button, is not remembered between
  connections, and stops (buttons released) when the tab loses focus.
* Not available to view-only clients or with `-threads`. Not set up for the
  Docker desktop, whose games and input devices are separate from the host's.

### Start automatically (systemd user services)

    mkdir -p ~/.config/systemd/user ~/.config/x11vnc-novnc
    cp contrib/systemd/*.service ~/.config/systemd/user/
    cp contrib/systemd/env.example ~/.config/x11vnc-novnc/env
    chmod 600 ~/.config/x11vnc-novnc/env
    # edit that file: set NOVNC_FILE_TOKEN and NOVNC_DIR
    systemctl --user daemon-reload
    systemctl --user enable --now x11vnc-novnc novnc-web

Create `~/.vnc/passwd` first, as above. If x11vnc cannot open the display, set
`DISPLAY` and `XAUTHORITY` in the env file (`echo $DISPLAY $XAUTHORITY` in a
desktop terminal). These units start with your user session; they do not show
the login screen.

## Remote access

Everything above listens on localhost and speaks plain HTTP. Tunnel it:

    ssh -L 6080:localhost:6080 -L 6081:localhost:6081 user@host

Then open http://localhost:6080/vnc.html on your own computer. Do not forward
these ports on your router.

## Wayland

x11vnc is an X11 program. In a Wayland session it can at most see XWayland
windows, not your whole desktop, and these changes do not alter that. Options:

* Log in to an "Xorg" / "X11" session, if your distribution still has one.
* On wlroots compositors (sway, Hyprland, river ...) you can use the Go
  server in `contrib/novnc-server` (`-backend wayland`): picture, mouse,
  keyboard, clipboard and monitor switching work with the noVNC fork.
  GNOME and KDE are not supported by it yet.
* Use a Wayland VNC server instead: for example `wayvnc` on wlroots
  compositors such as Sway, or your desktop's own remote desktop service.
  noVNC can connect to VNC servers, but the audio here is x11vnc (or QEMU)
  only, and the microphone is x11vnc only.
* Next to such a server, the file helper can be run by hand. With
  `WAYLAND_DISPLAY` set it uses `wl-copy` / `wl-paste` (package
  `wl-clipboard`). This path is **untested**.
* Use the Docker desktop above, which is independent of the host session.
