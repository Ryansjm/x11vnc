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
#include <sys/ioctl.h>
#ifdef __linux__
#include <sys/prctl.h>
#include <linux/uinput.h>
#define NOVNC_UINPUT 1
#endif

#define ENC_QEMU_AUDIO (-259)
#define ENC_FENCE      (-312)
/* private to this x11vnc and its noVNC companion ("nVM1") */
#define ENC_NOVNC_MIC  0x6e564d31
#define ENC_NOVNC_PAD  0x6e564d32

/*
 * Microphone messages use type 255 with this submessage, followed by a
 * 16 bit operation.  Client: start, stop, or data (32 bit length and
 * 16 kHz mono signed 16 bit little endian samples).  Server: stopped.
 */
#define MIC_SUBTYPE    77
#define MIC_START      0
#define MIC_STOP       1
#define MIC_DATA       2
#define MIC_MAX_CHUNK  8192
#define MIC_SINK       "novnc_mic_sink"
#define MIC_SOURCE     "novnc_mic"

/*
 * Gamepads: type 255, submessage 78 and a 16 bit operation.
 * Client, state (op 0): index (u8), buttons (u32, bit n is button n of the
 * browser's "standard" mapping), left X, left Y, right X, right Y (s16, up
 * is negative) and left and right trigger (u8). Release (op 1): index (u8).
 * Each becomes a virtual Xbox 360 style controller on this machine.
 */
#define PAD_SUBTYPE    78
#define PAD_STATE      0
#define PAD_RELEASE    1
#define PAD_MAX        4	/* per client */
#define PAD_TOTAL      8	/* all clients */
#define PAD_STATE_LEN  15
#define PAD_DEVICE     "/dev/uinput"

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
int novnc_mic = 0;
int novnc_gamepad = 0;

/* PulseAudio modules that we loaded, or -1 */
static long mic_sink_module = -1;
static long mic_source_module = -1;

typedef struct pad_state {
	int fd;			/* uinput device, -1 if none */
	uint32_t buttons;
	int16_t axis[4];
	unsigned char trigger[2];
	int hat[2];
} pad_state;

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
	int mic_announced;
	int pad_announced;
	pad_state pads[PAD_MAX];
	pid_t mic_pid;		/* playback process, 0 if none */
	int mic_fd;		/* its input, -1 if none */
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

/*
 * Run a short command, collecting its output.  The exit status is not
 * used, since x11vnc may be ignoring SIGCHLD.
 */
static void run_command(char *const argv[], char *out, size_t size) {
	int fds[2], i;
	size_t used = 0;
	ssize_t n;
	pid_t pid;

	out[0] = '\0';
	if (pipe(fds) != 0) {
		return;
	}
	pid = fork();
	if (pid == 0) {
		dup2(fds[1], 1);
		for (i = 3; i < 1024; i++) {
			close(i);
		}
		alarm(5);	/* survives exec: never hang x11vnc */
		execvp(argv[0], argv);
		_exit(127);
	}
	close(fds[1]);
	if (pid > 0) {
		while (used + 1 < size) {
			n = read(fds[0], out + used, size - used - 1);
			if (n < 0 && errno == EINTR) {
				continue;
			}
			if (n <= 0) {
				break;
			}
			used += n;
		}
		out[used] = '\0';
		close(fds[0]);
		waitpid(pid, NULL, 0);
	} else {
		close(fds[0]);
	}
}

/* is there a sink or source with exactly this name? */
static int pulse_has(const char *kind, const char *name) {
	char *argv[] = { "pactl", "list", "short", (char *) kind, NULL };
	char out[16384], field[128];

	run_command(argv, out, sizeof(out));
	snprintf(field, sizeof(field), "\t%s\t", name);
	return strstr(out, field) != NULL;
}

static long pulse_load(char *const argv[]) {
	char out[256], *end;
	long id;

	run_command(argv, out, sizeof(out));
	id = strtol(out, &end, 10);
	return (end != out && id >= 0) ? id : -1;
}

static void pulse_unload(long *id) {
	char num[32], out[64];
	char *argv[] = { "pactl", "unload-module", num, NULL };

	if (*id >= 0) {
		snprintf(num, sizeof(num), "%ld", *id);
		run_command(argv, out, sizeof(out));
		*id = -1;
	}
}

static void mic_remove_device(void) {
	pulse_unload(&mic_source_module);
	pulse_unload(&mic_sink_module);
}

/*
 * Client audio is played into a private null sink.  Applications record
 * from a source that mirrors it.  Existing devices of these names (made
 * by the administrator) are used as they are.
 */
static int mic_setup_device(void) {
	char *sink[] = { "pactl", "load-module", "module-null-sink",
	    "sink_name=" MIC_SINK,
	    "sink_properties=device.description=noVNC-microphone-input",
	    NULL };
	char *source[] = { "pactl", "load-module", "module-remap-source",
	    "master=" MIC_SINK ".monitor", "source_name=" MIC_SOURCE,
	    "source_properties=device.description=noVNC-microphone", NULL };
	char *get_default[] = { "pactl", "get-default-sink", NULL };
	char out[512];

	if (!pulse_has("sinks", MIC_SINK)) {
		mic_source_module = -1;
		mic_sink_module = pulse_load(sink);
	}
	if (pulse_has("sinks", MIC_SINK) &&
	    !pulse_has("sources", MIC_SOURCE)) {
		mic_source_module = pulse_load(source);
	}
	if (!pulse_has("sinks", MIC_SINK) ||
	    !pulse_has("sources", MIC_SOURCE)) {
		rfbLog("novnc: could not create the virtual microphone, not "
		    "offering it (needs pactl, pacat and a sound server)\n");
		mic_remove_device();
		return 0;
	}
	/* otherwise desktop sound would go to, and echo from, the mic */
	run_command(get_default, out, sizeof(out));
	out[strcspn(out, "\r\n")] = '\0';
	if (!strcmp(out, MIC_SINK)) {
		rfbLog("novnc: the microphone sink would be the default "
		    "output, not offering it. Set up a different default "
		    "sink first\n");
		mic_remove_device();
		return 0;
	}
	return 1;
}

static void mic_stop(novnc_client *c) {
	if (c->mic_fd >= 0) {
		stop_capture(c->mic_pid, c->mic_fd);
		c->mic_fd = -1;
		c->mic_pid = 0;
		rfbLog("novnc: microphone stopped\n");
	}
}

/* tell the client that the microphone is not (or no longer) working */
static void send_mic_stopped(rfbClientPtr cl) {
	unsigned char buf[4] = { MSG_QEMU, MIC_SUBTYPE, 0, 0 };
	send_msg(cl, buf, sizeof(buf));
}

static void mic_start(novnc_client *c) {
	int fds[2];
	pid_t pid;

	if (c->mic_fd >= 0) {
		return;
	}
	/* check again: playing to a missing sink may use the speakers */
	if (!mic_setup_device() || pipe(fds) != 0) {
		send_mic_stopped(c->cl);
		return;
	}
	pid = fork();
	if (pid < 0) {
		rfbLogPerror("novnc: fork");
		close(fds[0]);
		close(fds[1]);
		send_mic_stopped(c->cl);
		return;
	}
	if (pid == 0) {
		int i;
#ifdef __linux__
		prctl(PR_SET_PDEATHSIG, SIGKILL);
#endif
		dup2(fds[0], 0);
		dup2(2, 1);
		for (i = 3; i < 1024; i++) {
			close(i);
		}
		execlp("pacat", "pacat", "--playback", "--raw",
		    "--format=s16le", "--rate=16000", "--channels=1",
		    "--device=" MIC_SINK, "--latency-msec=60", (char *) NULL);
		perror("novnc: cannot run pacat");
		_exit(127);
	}
	close(fds[0]);
	fcntl(fds[1], F_SETFL, fcntl(fds[1], F_GETFL, 0) | O_NONBLOCK);
#ifdef F_SETPIPE_SZ
	/* about a quarter second, so delay cannot build up */
	fcntl(fds[1], F_SETPIPE_SZ, 8192);
#endif
	c->mic_pid = pid;
	c->mic_fd = fds[1];
	rfbLog("novnc: microphone started for %s\n", c->cl->host);
}

static void mic_write(novnc_client *c, const unsigned char *data, int len) {
	while (len > 0 && c->mic_fd >= 0) {
		/* writes up to PIPE_BUF are all or nothing */
		int part = len > 4096 ? 4096 : len;
		ssize_t n = write(c->mic_fd, data, part);

		if (n < 0 && errno == EINTR) {
			continue;
		}
		if (n < 0 && errno == EAGAIN) {
			return;		/* playback is behind: drop */
		}
		if (n <= 0) {
			rfbLog("novnc: microphone playback failed\n");
			mic_stop(c);
			send_mic_stopped(c->cl);
			return;
		}
		data += n;
		len -= n;
	}
}

/* the microphone is input, so view only rules apply to it */
static int mic_allowed(rfbClientPtr cl) {
	return !view_only && !cl->viewOnly && !unixpw_in_progress;
}

static void handle_mic(rfbClientPtr cl, novnc_client *c, int op) {
	unsigned char head[4], data[MIC_MAX_CHUNK];
	uint32_t len;

	if (!c->mic_announced || op > MIC_DATA) {
		rfbLog("novnc: unexpected microphone message\n");
		rfbCloseClient(cl);
		return;
	}
	if (op == MIC_DATA) {
		if (!read_msg(cl, head, sizeof(head))) {
			return;
		}
		len = get32(head);
		if (len > MIC_MAX_CHUNK || (len & 1)) {
			rfbLog("novnc: bad microphone data length\n");
			rfbCloseClient(cl);
			return;
		}
		if (!read_msg(cl, data, len)) {
			return;
		}
		/* view only clients may not feed input to applications */
		if (mic_allowed(cl)) {
			mic_write(c, data, len);
		}
	} else if (op == MIC_START) {
		if (!mic_allowed(cl)) {
			send_mic_stopped(cl);
		} else {
			mic_start(c);
		}
	} else {
		mic_stop(c);
	}
}

/* an empty rectangle of this encoding tells the client what can be used */
static void announce_private(rfbClientPtr cl, int encoding);
/* (the microphone one, kept under its old name) */
static void announce_private(rfbClientPtr cl, int encoding) {
	unsigned char buf[16];
	memset(buf, 0, sizeof(buf));
	put16(buf + 2, 1);
	put32(buf + 12, (uint32_t) encoding);
	send_msg(cl, buf, sizeof(buf));
}
static void announce_mic(rfbClientPtr cl) {
	announce_private(cl, ENC_NOVNC_MIC);
}

/* ---- gamepads ---- */

static int pads_open = 0;

#ifdef NOVNC_UINPUT

static void uinput_event(struct input_event *ev, int type, int code,
    int value) {
	memset(ev, 0, sizeof(*ev));
	ev->type = type;
	ev->code = code;
	ev->value = value;
}

static int pad_abs(int fd, int code, int min, int max, int fuzz, int flat) {
	struct uinput_abs_setup abs;

	memset(&abs, 0, sizeof(abs));
	abs.code = code;
	abs.absinfo.minimum = min;
	abs.absinfo.maximum = max;
	abs.absinfo.fuzz = fuzz;
	abs.absinfo.flat = flat;
	return ioctl(fd, UI_ABS_SETUP, &abs);
}

/* the Linux button code for each browser button, 0 for none */
static const int pad_button_code[17] = {
	BTN_A, BTN_B, BTN_X, BTN_Y, BTN_TL, BTN_TR, 0, 0,
	BTN_SELECT, BTN_START, BTN_THUMBL, BTN_THUMBR, 0, 0, 0, 0, BTN_MODE
};

static int pad_create(int number) {
	struct uinput_setup us;
	int fd, i, ok = 1;

	fd = open(PAD_DEVICE, O_WRONLY | O_NONBLOCK | O_CLOEXEC);
	if (fd < 0) {
		return -1;
	}
	ok &= ioctl(fd, UI_SET_EVBIT, EV_KEY) == 0;
	ok &= ioctl(fd, UI_SET_EVBIT, EV_ABS) == 0;
	for (i = 0; i < 17; i++) {
		if (pad_button_code[i]) {
			ok &= ioctl(fd, UI_SET_KEYBIT, pad_button_code[i]) == 0;
		}
	}
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_X) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_Y) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_RX) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_RY) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_Z) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_RZ) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_HAT0X) == 0;
	ok &= ioctl(fd, UI_SET_ABSBIT, ABS_HAT0Y) == 0;
	ok &= pad_abs(fd, ABS_X, -32768, 32767, 16, 128) == 0;
	ok &= pad_abs(fd, ABS_Y, -32768, 32767, 16, 128) == 0;
	ok &= pad_abs(fd, ABS_RX, -32768, 32767, 16, 128) == 0;
	ok &= pad_abs(fd, ABS_RY, -32768, 32767, 16, 128) == 0;
	ok &= pad_abs(fd, ABS_Z, 0, 255, 0, 0) == 0;
	ok &= pad_abs(fd, ABS_RZ, 0, 255, 0, 0) == 0;
	ok &= pad_abs(fd, ABS_HAT0X, -1, 1, 0, 0) == 0;
	ok &= pad_abs(fd, ABS_HAT0Y, -1, 1, 0, 0) == 0;
	memset(&us, 0, sizeof(us));
	/* the identity of an Xbox 360 controller, so games know the layout */
	us.id.bustype = BUS_USB;
	us.id.vendor = 0x045e;
	us.id.product = 0x028e;
	us.id.version = 0x0110;
	snprintf(us.name, sizeof(us.name), "noVNC Gamepad %d", number);
	ok &= ioctl(fd, UI_DEV_SETUP, &us) == 0;
	ok &= ioctl(fd, UI_DEV_CREATE) == 0;
	if (!ok) {
		close(fd);
		return -1;
	}
	return fd;
}

static void pad_destroy(pad_state *p) {
	if (p->fd >= 0) {
		ioctl(p->fd, UI_DEV_DESTROY);
		close(p->fd);
		p->fd = -1;
		pads_open--;
	}
}

/* write the differences to the device as one batch */
static void pad_update(pad_state *p, uint32_t buttons, const int16_t *axis,
    const unsigned char *trigger, const int *hat) {
	struct input_event ev[40];
	int n = 0, i;

	for (i = 0; i < 17; i++) {
		if (pad_button_code[i] &&
		    ((buttons ^ p->buttons) & (1u << i))) {
			uinput_event(&ev[n++], EV_KEY, pad_button_code[i],
			    (buttons >> i) & 1);
		}
	}
	for (i = 0; i < 4; i++) {
		if (axis[i] != p->axis[i]) {
			static const int code[4] =
			    { ABS_X, ABS_Y, ABS_RX, ABS_RY };
			uinput_event(&ev[n++], EV_ABS, code[i], axis[i]);
		}
	}
	for (i = 0; i < 2; i++) {
		if (trigger[i] != p->trigger[i]) {
			uinput_event(&ev[n++], EV_ABS, i ? ABS_RZ : ABS_Z,
			    trigger[i]);
		}
		if (hat[i] != p->hat[i]) {
			uinput_event(&ev[n++], EV_ABS,
			    i ? ABS_HAT0Y : ABS_HAT0X, hat[i]);
		}
	}
	if (n > 0) {
		uinput_event(&ev[n++], EV_SYN, SYN_REPORT, 0);
		/* a pad that is behind is better off losing a report */
		if (write(p->fd, ev, n * sizeof(ev[0])) < 0 &&
		    errno != EAGAIN) {
			rfbLogPerror("novnc: gamepad write");
		}
	}
	p->buttons = buttons;
	memcpy(p->axis, axis, sizeof(p->axis));
	memcpy(p->trigger, trigger, sizeof(p->trigger));
	memcpy(p->hat, hat, sizeof(p->hat));
}

static int pad_available(void) {
	static double checked = 0.0;
	static int result = 0;
	double now = dnow();
	int fd;

	if (checked > 0.0 && now - checked < PROBE_CACHE) {
		return result;
	}
	checked = now;
	fd = open(PAD_DEVICE, O_WRONLY | O_NONBLOCK | O_CLOEXEC);
	if (fd < 0) {
		rfbLog("novnc: gamepads are not offered: cannot open %s (%s)\n",
		    PAD_DEVICE, strerror(errno));
		result = 0;
	} else {
		close(fd);
		result = 1;
	}
	return result;
}

#else	/* no uinput: nothing to offer */

static void pad_destroy(pad_state *p) {
	(void) p;
}
static int pad_create(int number) {
	(void) number;
	return -1;
}
static void pad_update(pad_state *p, uint32_t buttons, const int16_t *axis,
    const unsigned char *trigger, const int *hat) {
	(void) p; (void) buttons; (void) axis; (void) trigger; (void) hat;
}
static int pad_available(void) {
	return 0;
}

#endif

static void pads_release(novnc_client *c) {
	int i;
	for (i = 0; i < PAD_MAX; i++) {
		pad_destroy(&c->pads[i]);
	}
}

/* like the microphone, this is input and follows the view only rules */
static int pad_allowed(rfbClientPtr cl) {
	return !view_only && !cl->viewOnly && !unixpw_in_progress;
}

static void handle_pad(rfbClientPtr cl, novnc_client *c, int op) {
	unsigned char data[PAD_STATE_LEN];
	int16_t axis[4];
	int hat[2], i, index;
	uint32_t buttons;
	pad_state *p;

	if (!c->pad_announced || op > PAD_RELEASE) {
		rfbLog("novnc: unexpected gamepad message\n");
		rfbCloseClient(cl);
		return;
	}
	if (!read_msg(cl, data, op == PAD_STATE ? PAD_STATE_LEN : 1)) {
		return;
	}
	index = data[0];
	if (index >= PAD_MAX) {
		rfbLog("novnc: bad gamepad number\n");
		rfbCloseClient(cl);
		return;
	}
	p = &c->pads[index];
	if (op == PAD_RELEASE) {
		if (p->fd >= 0) {
			rfbLog("novnc: gamepad %d removed\n", index + 1);
		}
		pad_destroy(p);
		return;
	}
	if (!pad_allowed(cl)) {
		return;
	}
	if (p->fd < 0) {
		if (pads_open >= PAD_TOTAL) {
			return;
		}
		p->fd = pad_create(index + 1);
		if (p->fd < 0) {
			rfbLog("novnc: cannot create a gamepad (%s)\n",
			    strerror(errno));
			return;
		}
		pads_open++;
		p->buttons = 0;
		memset(p->axis, 0, sizeof(p->axis));
		memset(p->trigger, 0, sizeof(p->trigger));
		memset(p->hat, 0, sizeof(p->hat));
		rfbLog("novnc: gamepad %d added for %s\n", index + 1, cl->host);
	}
	buttons = get32(data + 1);
	for (i = 0; i < 4; i++) {
		axis[i] = (int16_t) ((data[5 + 2 * i] << 8) | data[6 + 2 * i]);
	}
	/* the directional pad is buttons 12 to 15: up, down, left, right */
	hat[0] = ((buttons >> 15) & 1) - ((buttons >> 14) & 1);
	hat[1] = ((buttons >> 13) & 1) - ((buttons >> 12) & 1);
	pad_update(p, buttons, axis, data + 13, hat);
}

void novnc_cleanup(void) {
	novnc_client *c;
	for (c = clients; c != NULL; c = c->next) {
		mic_stop(c);
		pads_release(c);
	}
	mic_remove_device();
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
	int i;
	if (c == NULL) {
		c = (novnc_client *) calloc(1, sizeof(*c));
		if (c == NULL) {
			return NULL;
		}
		c->cl = cl;
		c->channels = 2;
		c->frequency = 44100;
		c->fd = -1;
		c->mic_fd = -1;
		for (i = 0; i < PAD_MAX; i++) {
			c->pads[i].fd = -1;
		}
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

	if (encoding == ENC_NOVNC_MIC) {
		c = (novnc_client *) *data;
		if (novnc_mic && !use_threads && !view_only && !cl->viewOnly &&
		    (c == NULL || !c->mic_announced) && mic_setup_device()) {
			c = new_data(cl, data);
			if (c != NULL) {
				c->mic_announced = 1;
				announce_mic(cl);
			}
		}
		return TRUE;
	}

	if (encoding == ENC_NOVNC_PAD) {
		c = (novnc_client *) *data;
		if (novnc_gamepad && !use_threads && !view_only &&
		    !cl->viewOnly && (c == NULL || !c->pad_announced) &&
		    pad_available()) {
			c = new_data(cl, data);
			if (c != NULL) {
				c->pad_announced = 1;
				announce_private(cl, ENC_NOVNC_PAD);
			}
		}
		return TRUE;
	}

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
	if (head[0] == MIC_SUBTYPE) {
		handle_mic(cl, c, op);
		return;
	}
	if (head[0] == PAD_SUBTYPE) {
		handle_pad(cl, c, op);
		return;
	}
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
	mic_stop(c);
	pads_release(c);
	for (p = &clients; *p != NULL; p = &(*p)->next) {
		if (*p == c) {
			*p = c->next;
			break;
		}
	}
	free(c);
}

static int encodings[] = {
	ENC_FENCE, ENC_QEMU_AUDIO, ENC_NOVNC_MIC, ENC_NOVNC_PAD, 0
};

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
	if (novnc_mic && use_threads) {
		rfbLog("novnc: -novnc_mic is not supported with -threads\n");
	}
	if (novnc_gamepad && use_threads) {
		rfbLog("novnc: -novnc_gamepad is not supported with -threads\n");
	}
}
