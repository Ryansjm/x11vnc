# Container image for the x11vnc + noVNC stack, see docker-compose.yml.
# Needs BuildKit (the default in current Docker).

# The noVNC web client. Override with: --build-context novnc=/path/to/noVNC
FROM scratch AS novnc
ADD https://github.com/Ryansjm/noVNC.git#audio-files-clipboard /

FROM ubuntu:24.04 AS build
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y \
    --no-install-recommends build-essential autoconf automake pkg-config \
    libvncserver-dev libx11-dev libxtst-dev libxext-dev libxdamage-dev \
    libxfixes-dev libxrandr-dev libxinerama-dev libxi-dev libssl-dev
COPY . /src
WORKDIR /src
RUN autoreconf -fi && ./configure && make -j"$(nproc)" && \
    make install DESTDIR=/out

FROM ubuntu:24.04
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y \
    --no-install-recommends libvncserver1 libvncclient1 libx11-6 libxtst6 \
    libxext6 libxdamage1 libxfixes3 libxrandr2 libxinerama1 libxi6 libssl3 \
    xvfb xauth x11-utils openbox xterm xclip pulseaudio pulseaudio-utils \
    python3 websockify && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /
COPY --from=novnc / /opt/novnc
COPY contrib/docker/entrypoint.sh /usr/local/bin/stack-entrypoint
RUN useradd --create-home --uid 1000 vnc && \
    install -d -o vnc -g vnc /shared && \
    install -d -m 1777 /tmp/.X11-unix && \
    chmod 755 /usr/local/bin/stack-entrypoint
USER vnc
WORKDIR /home/vnc
ENTRYPOINT ["stack-entrypoint"]
CMD ["desktop"]
