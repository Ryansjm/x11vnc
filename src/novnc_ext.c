/*
 * Extensions used by noVNC: QEMU audio, Fence, UTF-8 clipboard input
 * and launching the noVNC file transfer helper.
 *
 * This file is part of x11vnc and is distributed under the same license
 * (GPL version 2 or later, see COPYING).
 */

#include "x11vnc.h"
#include "options.h"
#include "xevents.h"
#include "unixpw.h"
#include "novnc_ext.h"

#include <signal.h>
#include <sys/wait.h>
#ifdef __linux__
#include <sys/prctl.h>
#endif

#define ENC_QEMU_AUDIO (-259)
#define ENC_FENCE      (-312)

#define MSG_FENCE 248
#define MSG_QEMU  255

#define FENCE_BLOCK_BEFORE 0x00000001u
#define FENCE_BLOCK_AFTER  0x00000002u
#define FENCE_REQUEST      0x80000000u

#define AUDIO_CHUNK 4096

#define PROBE_MS      1000	/* longest wait when testing capture */
#define PROBE_CACHE   30.0	/* seconds a probe result is reused */
#define RESTART_DELAY 2.0	/* seconds before capture is restarted */
#define MAX_RESTARTS  5		/* consecutive, without any data */

int novnc_audio = 0;
char *novnc_audio_source = NULL;
char *novnc_files_dir = NULL;
char *novnc_files_origin = NULL;
char *novnc_files_helper = NULL;
char *novnc_files_listen = NULL;
int novnc_clipboard = 0;

typedef struct novnc_client {
	rfbClientPtr cl;
	int fence_sent;
	int audio_announced;
	int channels;
	int frequency;
	pid_t pid;		/* capture process, 0 if none */
	int fd;			/* its output, -1 if none */
	int restarts;
	double restart_at;	/* 0 if no restart is pending */
	struct novnc_client *next;
} novnc_client;

/* only touched from the main thread, audio is disabled with -threads */
static novnc_client *clients = NULL;

static void put16(unsigned char *p, unsigned int v) {
	p[0] = (v >> 8) & 0xff;
	p[1] = v & 0xff;
}

static void put32(unsigned char *p, uint32_t v) {
	put16(p, v >> 16);
	put16(p + 2, v & 0xffff);
}

static uint32_t get32(const unsigned char *p) {
	return ((uint32_t) p[0] << 24) | ((uint32_t) p[1] << 16) |
	    ((uint32_t) p[2] << 8) | p[3];
}

/* send one whole message, closing the client on failure */
static int send_msg(rfbClientPtr cl, unsigned char *buf, int len) {
	int ok;
	LOCK(cl->sendMutex);
	ok = rfbWriteExact(cl, (char *) buf, len) > 0;
	UNLOCK(cl->sendMutex);
	if (!ok) {
		rfbLogPerror("novnc: write");
		rfbCloseClient(cl);
	}
	return ok;
}

static int read_msg(rfbClientPtr cl, unsigned char *buf, int len) {
	if (len == 0) {
		return 1;
	}
	if (rfbReadExact(cl, (char *) buf, len) <= 0) {
		rfbCloseClient(cl);
		return 0;
	}
	return 1;
}

static void send_fence(rfbClientPtr cl, uint32_t flags,
    const unsigned char *payload, int len) {
	unsigned char buf[9 + 64];
	memset(buf, 0, sizeof(buf));
	buf[0] = MSG_FENCE;
	put32(buf + 4, flags);
	buf[8] = len;
	if (len > 0) {
		memcpy(buf + 9, payload, len);
	}
	send_msg(cl, buf, 9 + len);
}

static void send_audio_op(rfbClientPtr cl, int op) {
	unsigned char buf[4] = { MSG_QEMU, 1, 0, 0 };
	put16(buf + 2, op);
	send_msg(cl, buf, sizeof(buf));
}

/* an empty rectangle tells the client that audio is available */
static void announce_audio(rfbClientPtr cl) {
	unsigned char buf[16];
	memset(buf, 0, sizeof(buf));
	buf[0] = 0;		/* FramebufferUpdate */
	put16(buf + 2, 1);	/* one rectangle */
	put32(buf + 12, (uint32_t) ENC_QEMU_AUDIO);
	send_msg(cl, buf, sizeof(buf));
}

static void start_file_helper(void);

/* returns the capture process and the read end of its output */
static pid_t spawn_capture(int frequency, int channels, int *out) {
	int fds[2];
	pid_t pid;
	char rate[32], chans[32], device[512];

	snprintf(rate, sizeof(rate), "--rate=%d", frequency);
	snprintf(chans, sizeof(chans), "--channels=%d", channels);
	snprintf(device, sizeof(device), "--device=%s",
	    novnc_audio_source ? novnc_audio_source : "@DEFAULT_MONITOR@");

	if (pipe(fds) != 0) {
		rfbLogPerror("novnc: pipe");
		return -1;
	}
	pid = fork();
	if (pid < 0) {
		rfbLogPerror("novnc: fork");
		close(fds[0]);
		close(fds[1]);
		return -1;
	}
	if (pid == 0) {
		int i;
#ifdef __linux__
		prctl(PR_SET_PDEATHSIG, SIGKILL);
#endif
		dup2(fds[1], 1);
		/* don't leak client or listening sockets */
		for (i = 3; i < 1024; i++) {
			close(i);
		}
		/* works with PulseAudio and with pipewire-pulse */
		execlp("parec", "parec", "--raw", "--format=s16le", rate,
		    chans, device, "--latency-msec=40", (char *) NULL);
		perror("novnc: cannot run parec");
		_exit(127);
	}
	close(fds[1]);
	fcntl(fds[0], F_SETFL, fcntl(fds[0], F_GETFL, 0) | O_NONBLOCK);
	*out = fds[0];
	return pid;
}

static void stop_capture(pid_t pid, int fd) {
	close(fd);
	/* SIGKILL so that the wait cannot hang */
	kill(pid, SIGKILL);
	waitpid(pid, NULL, 0);
}

/*
 * Only offer audio if capture really works, so that clients don't show a
 * button that does nothing. A broken setup makes parec exit quickly.
 */
static int audio_available(void) {
	static double checked = 0.0;
	static int result = 0;
	pid_t pid;
	int fd, waited, ok = 1;
	char buf[256];

	if (checked != 0.0 && dnow() < checked + PROBE_CACHE) {
		return result;
	}
	pid = spawn_capture(44100, 2, &fd);
	if (pid < 0) {
		return 0;
	}
	for (waited = 0; waited < PROBE_MS; waited += 20) {
		int n = read(fd, buf, sizeof(buf));
		if (n > 0) {
			break;
		}
		if (n == 0 || (errno != EAGAIN && errno != EINTR)) {
			ok = 0;
			break;
		}
		usleep(20 * 1000);
	}
	stop_capture(pid, fd);
	checked = dnow();
	result = ok;
	if (!ok) {
		rfbLog("novnc: audio capture does not work, not offering "
		    "audio (is parec installed and a sound server running "
		    "for this user?)\n");
	}
	return ok;
}

static void audio_stop(novnc_client *c) {
	c->restart_at = 0.0;
	if (c->fd >= 0) {
		stop_capture(c->pid, c->fd);
		c->fd = -1;
		c->pid = 0;
	}
}

static void audio_start(novnc_client *c) {
	if (c->fd >= 0) {
		return;
	}
	c->restart_at = 0.0;
	c->pid = spawn_capture(c->frequency, c->channels, &c->fd);
	if (c->pid < 0) {
		c->pid = 0;
		c->fd = -1;
		return;
	}
	rfbLog("novnc: audio started for %s (%d Hz, %d channels)\n",
	    c->cl->host, c->frequency, c->channels);
	send_audio_op(c->cl, 1);	/* stream begin */
}

static int writable(int sock) {
	fd_set set;
	struct timeval tv = { 0, 0 };
	if (sock < 0 || sock >= FD_SETSIZE) {
		return 0;
	}
	FD_ZERO(&set);
	FD_SET(sock, &set);
	return select(sock + 1, NULL, &set, NULL, &tv) > 0;
}

/* called from the main loop, between other protocol messages */
void novnc_audio_pump(void) {
	novnc_client *c, *next;

	start_file_helper();

	for (c = clients; c != NULL; c = next) {
		int i;
		next = c->next;

		if (c->restart_at != 0.0 && dnow() >= c->restart_at) {
			audio_start(c);
		}

		/* bounded, so audio cannot starve the screen updates */
		for (i = 0; i < 16 && c->fd >= 0; i++) {
			unsigned char buf[8 + AUDIO_CHUNK];
			int n;

			if (c->cl->sock < 0) {
				break;
			}
			n = read(c->fd, buf + 8, AUDIO_CHUNK);
			if (n < 0 && (errno == EAGAIN || errno == EINTR)) {
				break;
			}
			if (n <= 0) {
				rfbLog("novnc: audio capture ended\n");
				audio_stop(c);
				/* e.g. the sound server was restarted */
				if (c->restarts < MAX_RESTARTS) {
					c->restarts++;
					c->restart_at = dnow() + RESTART_DELAY;
				}
				send_audio_op(c->cl, 0);	/* stream end */
				break;
			}
			c->restarts = 0;
			/* drop data rather than block on a slow client */
			if (!writable(c->cl->sock)) {
				continue;
			}
			buf[0] = MSG_QEMU;
			buf[1] = 1;
			put16(buf + 2, 2);	/* data */
			put32(buf + 4, n);
			if (!send_msg(c->cl, buf, 8 + n)) {
				break;
			}
		}
	}
}

static novnc_client *new_data(rfbClientPtr cl, void **data) {
	novnc_client *c = (novnc_client *) *data;
	if (c == NULL) {
		c = (novnc_client *) calloc(1, sizeof(*c));
		if (c == NULL) {
			return NULL;
		}
		c->cl = cl;
		c->channels = 2;
		c->frequency = 44100;
		c->fd = -1;
		c->next = clients;
		clients = c;
		*data = c;
	}
	return c;
}

static rfbBool ext_new_client(rfbClientPtr cl, void **data) {
	(void) cl;
	(void) data;
	return FALSE;	/* only enabled by the encodings below */
}

static rfbBool ext_encoding(rfbClientPtr cl, void **data, int encoding) {
	novnc_client *c;

	if (encoding != ENC_FENCE &&
	    !(encoding == ENC_QEMU_AUDIO && novnc_audio && !use_threads)) {
		/* claim the audio encoding quietly even when disabled */
		return encoding == ENC_QEMU_AUDIO;
	}
	if (encoding == ENC_QEMU_AUDIO &&
	    (*data == NULL || !((novnc_client *) *data)->audio_announced) &&
	    !audio_available()) {
		return TRUE;
	}
	c = new_data(cl, data);
	if (c == NULL) {
		return FALSE;
	}
	/* Fence is not safe with the separate threads of -threads */
	if (encoding == ENC_FENCE && !use_threads && !c->fence_sent) {
		c->fence_sent = 1;
		send_fence(cl, FENCE_REQUEST, NULL, 0);
	}
	if (encoding == ENC_QEMU_AUDIO && !c->audio_announced) {
		c->audio_announced = 1;
		announce_audio(cl);
	}
	return TRUE;
}

static void handle_fence(rfbClientPtr cl) {
	unsigned char head[8], payload[64];
	uint32_t flags;
	int len;

	if (!read_msg(cl, head, sizeof(head))) {
		return;
	}
	flags = get32(head + 3);
	len = head[7];
	if (len > (int) sizeof(payload)) {
		rfbLog("novnc: fence payload too long\n");
		rfbCloseClient(cl);
		return;
	}
	if (!read_msg(cl, payload, len)) {
		return;
	}
	/* messages are handled in order, so we can reply right away */
	if (flags & FENCE_REQUEST) {
		send_fence(cl, flags & (FENCE_BLOCK_BEFORE | FENCE_BLOCK_AFTER),
		    payload, len);
	}
}

static void handle_qemu(rfbClientPtr cl, novnc_client *c) {
	unsigned char head[3], fmt[6];
	int op;

	if (!read_msg(cl, head, sizeof(head))) {
		return;
	}
	op = (head[1] << 8) | head[2];
	if (head[0] != 1 || op > 2 || !c->audio_announced) {
		rfbLog("novnc: unsupported QEMU message\n");
		rfbCloseClient(cl);
		return;
	}
	if (op == 2) {		/* set format */
		uint32_t freq;
		if (!read_msg(cl, fmt, sizeof(fmt))) {
			return;
		}
		freq = get32(fmt + 2);
		/* only signed 16 bit samples */
		if (fmt[0] != 3 || fmt[1] < 1 || fmt[1] > 2 ||
		    freq < 8000 || freq > 48000) {
			rfbLog("novnc: unsupported audio format\n");
			rfbCloseClient(cl);
			return;
		}
		c->channels = fmt[1];
		c->frequency = freq;
	} else if (op == 0) {	/* enable */
		if (!unixpw_in_progress) {
			c->restarts = 0;
			audio_start(c);
		}
	} else {		/* disable */
		int running = c->fd >= 0;
		audio_stop(c);
		if (running) {
			send_audio_op(cl, 0);
		}
	}
}

static rfbBool ext_message(rfbClientPtr cl, void *data,
    const rfbClientToServerMsg *msg) {
	if (msg->type == MSG_FENCE) {
		handle_fence(cl);
		return TRUE;
	}
	if (msg->type == MSG_QEMU) {
		if (data == NULL) {
			rfbLog("novnc: unexpected QEMU message\n");
			rfbCloseClient(cl);
		} else {
			handle_qemu(cl, (novnc_client *) data);
		}
		return TRUE;
	}
	return FALSE;
}

static void ext_close(rfbClientPtr cl, void *data) {
	novnc_client *c = (novnc_client *) data, **p;
	(void) cl;
	if (c == NULL) {
		return;
	}
	audio_stop(c);
	for (p = &clients; *p != NULL; p = &(*p)->next) {
		if (*p == c) {
			*p = c->next;
			break;
		}
	}
	free(c);
}

static int encodings[] = { ENC_FENCE, ENC_QEMU_AUDIO, 0 };

static rfbProtocolExtension extension = {
	ext_new_client,
	NULL,
	encodings,
	ext_encoding,
	ext_message,
	ext_close,
	NULL,
	NULL,
	NULL
};

/*
 * libvncserver passes extended clipboard text to a separate UTF-8
 * callback.  X11 cut buffers hold Latin-1, so convert and then take the
 * same path (with the same permission checks) as ordinary cut text.
 */
static void xcut_receive_utf8(char *text, int len, rfbClientPtr cl) {
	const unsigned char *in = (const unsigned char *) text;
	char *out;
	int i = 0, n = 0;

	if (text == NULL || len <= 0) {
		return;
	}
	out = (char *) malloc((size_t) len + 1);
	if (out == NULL) {
		return;
	}
	while (i < len && in[i] != '\0') {
		if (in[i] < 0x80) {
			out[n++] = in[i++];
		} else if ((in[i] == 0xc2 || in[i] == 0xc3) && i + 1 < len &&
		    (in[i+1] & 0xc0) == 0x80) {
			out[n++] = ((in[i] & 0x03) << 6) | (in[i+1] & 0x3f);
			i += 2;
		} else {
			out[n++] = '?';
			i++;
			while (i < len && (in[i] & 0xc0) == 0x80) {
				i++;
			}
		}
	}
	out[n] = '\0';
	if (n > 0) {
		xcut_receive(out, n, cl);
	}
	free(out);
}

static void start_file_helper(void) {
	static int started = 0;
	pid_t pid;
	const char *helper = novnc_files_helper ?
	    novnc_files_helper : "novnc-file-server";
	const char *display = (dpy != NULL && !raw_fb_str) ?
	    DisplayString(dpy) : NULL;

	if (started || novnc_files_dir == NULL) {
		if (!started && novnc_clipboard) {
			started = 1;
			rfbLog("novnc: -novnc_clipboard needs -novnc_files\n");
		}
		return;
	}
	started = 1;
	pid = fork();
	if (pid < 0) {
		rfbLogPerror("novnc: fork");
		return;
	}
	if (pid == 0) {
		const char *args[12];
		int i, n = 0;
#ifdef __linux__
		prctl(PR_SET_PDEATHSIG, SIGTERM);
#endif
		/* stdout may be the VNC connection with -inetd */
		dup2(2, 1);
		for (i = 3; i < 1024; i++) {
			close(i);
		}
		/* the clipboard tools must use the display we are serving */
		if (display != NULL) {
			setenv("DISPLAY", display, 1);
		}
		args[n++] = helper;
		if (novnc_files_origin != NULL) {
			args[n++] = "--origin";
			args[n++] = novnc_files_origin;
		}
		if (novnc_files_listen != NULL) {
			args[n++] = "--host";
			args[n++] = novnc_files_listen;
		}
		if (novnc_clipboard) {
			args[n++] = "--clipboard";
		}
		/* "--" keeps the directory from being read as an option */
		args[n++] = "--";
		args[n++] = novnc_files_dir;
		args[n] = NULL;
		execvp(helper, (char * const *) args);
		perror("novnc: cannot run the file helper");
		_exit(127);
	}
	rfbLog("novnc: started file helper for %s\n", novnc_files_dir);
}

void novnc_init(rfbScreenInfoPtr s) {
	static int registered = 0;

#ifdef LIBVNCSERVER_HAVE_LIBZ
	s->setXCutTextUTF8 = xcut_receive_utf8;
#endif
	if (!registered) {
		registered = 1;
		rfbRegisterProtocolExtension(&extension);
	}
	if (novnc_audio && use_threads) {
		rfbLog("novnc: -novnc_audio is not supported with -threads\n");
	}
}
