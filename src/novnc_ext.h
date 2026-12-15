/*
 * Extensions used by noVNC: QEMU audio, Fence, UTF-8 clipboard input
 * and launching the noVNC file transfer helper.
 *
 * This file is part of x11vnc and is distributed under the same license
 * (GPL version 2 or later, see COPYING).
 */
#ifndef _X11VNC_NOVNC_EXT_H
#define _X11VNC_NOVNC_EXT_H

extern int novnc_audio;
extern char *novnc_audio_source;
extern char *novnc_files_dir;
extern char *novnc_files_origin;
extern char *novnc_files_helper;
extern char *novnc_files_listen;
extern int novnc_clipboard;
extern int novnc_mic;
extern int novnc_gamepad;
extern int novnc_video;
extern int novnc_vmonitor;

extern void novnc_init(rfbScreenInfoPtr s);
extern void novnc_audio_pump(void);
extern void novnc_cleanup(void);

#endif /* _X11VNC_NOVNC_EXT_H */
