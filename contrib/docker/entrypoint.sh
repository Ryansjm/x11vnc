#!/bin/sh
# One image, three roles: desktop (Xvfb + sound + x11vnc), files, web
set -e

require() {
    eval "value=\${$1:-}"
    if [ -z "$value" ]; then
        echo "$1 must be set" >&2
        exit 1
    fi
}

case "$1" in
desktop)
    require VNC_PASSWORD
    export DISPLAY=:0 XDG_RUNTIME_DIR=/tmp/runtime
    mkdir -p -m 700 "$XDG_RUNTIME_DIR"
    # left over if the container is restarted
    rm -f /tmp/.X0-lock /tmp/.X11-unix/X0
    # no TCP: only containers sharing the socket volume can connect
    Xvfb :0 -screen 0 "${SCREEN_SIZE:-1280x800x24}" -nolisten tcp &
    tries=0
    until xdpyinfo >/dev/null 2>&1; do
        tries=$((tries + 1))
        [ "$tries" -lt 100 ] || { echo "Xvfb did not start" >&2; exit 1; }
        sleep 0.1
    done
    # a window manager also lets x11vnc set up the clipboard promptly
    openbox &
    xterm &
    # virtual sound card: what applications play is what gets streamed
    pulseaudio --daemonize=yes --exit-idle-time=-1
    pactl load-module module-null-sink sink_name=vnc >/dev/null
    pactl set-default-sink vnc
    # the browser's microphone. Made here so applications see it from the
    # start; x11vnc uses devices of these names if they exist
    pactl load-module module-null-sink sink_name=novnc_mic_sink >/dev/null
    pactl load-module module-remap-source master=novnc_mic_sink.monitor \
        source_name=novnc_mic \
        source_properties=device.description=noVNC-microphone >/dev/null
    pactl set-default-source novnc_mic
    pactl set-default-sink vnc
    x11vnc -storepasswd "$VNC_PASSWORD" "$HOME/.vncpass" >/dev/null 2>&1
    unset VNC_PASSWORD
    exec x11vnc -display :0 -rfbport 5900 -rfbauth "$HOME/.vncpass" \
        -forever -shared -noipv6 -novnc_audio -novnc_mic
    ;;
files)
    require NOVNC_FILE_TOKEN
    export DISPLAY=:0
    # listens on all container interfaces; compose limits who can reach it
    exec novnc-file-server --host 0.0.0.0 --clipboard \
        --origin "${NOVNC_ORIGIN:-http://localhost:6080}" \
        --origin "${NOVNC_ORIGIN_ALT:-http://127.0.0.1:6080}" /shared
    ;;
web)
    exec websockify --web /opt/novnc 6080 desktop:5900
    ;;
*)
    exec "$@"
    ;;
esac
