#!/usr/bin/env python3
"""Minimal file transfer helper for noVNC.

Run this on the machine whose files you want to reach. It serves a single
flat directory. Every request needs the access token.

    GET /files          list files
    GET /files/<name>   download
    PUT /files/<name>   upload (never overwrites)

With --clipboard, it can also read and write the desktop clipboard
(needs xclip on X11, or wl-clipboard on Wayland):

    GET|PUT /clipboard/text    UTF-8 text
    GET|PUT /clipboard/image   PNG image

It speaks plain HTTP: keep it on localhost and use an SSH tunnel or a
TLS reverse proxy for remote access.
"""

import argparse
import hmac
import json
import os
import secrets
import shutil
import stat
import subprocess
import tempfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import quote, unquote, urlsplit

CHUNK = 64 * 1024
CLIPBOARD_LIMIT = 20 * 1024 * 1024
CLIPBOARD_TIMEOUT = 10
PNG_MAGIC = b'\x89PNG\r\n\x1a\n'
CLIPBOARD_TYPES = {'text': 'text/plain;charset=utf-8', 'image': 'image/png'}


def clipboard_command(kind, write):
    if os.environ.get('WAYLAND_DISPLAY'):
        if write:
            return ['wl-copy', '--type', CLIPBOARD_TYPES[kind]]
        return ['wl-paste', '--no-newline', '--type',
                'image/png' if kind == 'image' else 'text']
    target = 'image/png' if kind == 'image' else 'UTF8_STRING'
    return ['xclip', '-selection', 'clipboard', '-target', target,
            '-in' if write else '-out']


def read_clipboard(kind):
    """Returns the clipboard content, or None if there is none"""
    with tempfile.TemporaryFile() as out:
        result = subprocess.run(clipboard_command(kind, False),
                                stdin=subprocess.DEVNULL, stdout=out,
                                stderr=subprocess.DEVNULL,
                                timeout=CLIPBOARD_TIMEOUT)
        if result.returncode != 0:
            return None
        out.seek(0)
        return out.read(CLIPBOARD_LIMIT + 1)


def write_clipboard(kind, data):
    # Both tools leave a background process behind to serve the data, so
    # it must not inherit any pipes that we would wait on
    subprocess.run(clipboard_command(kind, True), input=data,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                   timeout=CLIPBOARD_TIMEOUT, check=True,
                   start_new_session=True)


def valid_name(name):
    # No paths, hidden files or control characters
    return (0 < len(name.encode('utf-8', 'replace')) <= 255
            and not name.startswith('.')
            and '/' not in name and '\\' not in name
            and name.isprintable())


class Handler(BaseHTTPRequestHandler):
    timeout = 60

    def end_headers(self):
        origin = self.headers.get('Origin') if self.headers else None
        if origin in self.server.origins:
            self.send_header('Access-Control-Allow-Origin', origin)
            self.send_header('Vary', 'Origin')
        self.send_header('X-Content-Type-Options', 'nosniff')
        self.send_header('Cache-Control', 'no-store')
        super().end_headers()

    def reply(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_OPTIONS(self):
        self.send_response(204)
        self.send_header('Access-Control-Allow-Methods', 'GET, PUT')
        self.send_header('Access-Control-Allow-Headers',
                         'Authorization, Content-Type')
        self.end_headers()

    def authorized(self):
        given = self.headers.get('Authorization', '').encode('latin-1')
        expected = ('Bearer ' + self.server.token).encode()
        if hmac.compare_digest(given, expected):
            return True
        self.reply(401, {'error': 'Invalid token'})
        return False

    def file_name(self):
        path = urlsplit(self.path).path
        if path.startswith('/files/'):
            name = unquote(path[len('/files/'):])
            if valid_name(name):
                return name
        self.reply(400, {'error': 'Invalid file name'})
        return None

    def clipboard_kind(self):
        """None if this isn't a clipboard request, False if refused"""
        path = urlsplit(self.path).path
        if not path.startswith('/clipboard/'):
            return None
        kind = path[len('/clipboard/'):]
        if not self.server.clipboard:
            self.reply(403, {'error': 'Clipboard access is not enabled'})
        elif kind not in CLIPBOARD_TYPES:
            self.reply(404, {'error': 'Not found'})
        else:
            return kind
        return False

    def get_clipboard(self, kind):
        try:
            data = read_clipboard(kind)
        except (OSError, subprocess.SubprocessError):
            self.reply(500, {'error': 'Could not read the clipboard'})
            return
        if not data or (kind == 'image' and not data.startswith(PNG_MAGIC)):
            self.reply(404, {'error': 'No %s on the clipboard' % kind})
        elif len(data) > CLIPBOARD_LIMIT:
            self.reply(413, {'error': 'Clipboard content too large'})
        else:
            self.send_response(200)
            self.send_header('Content-Type', CLIPBOARD_TYPES[kind])
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    def put_clipboard(self, kind, length):
        if length > CLIPBOARD_LIMIT:
            self.reply(413, {'error': 'Clipboard content too large'})
            return
        data = self.rfile.read(length)
        if len(data) != length:
            return  # Client went away
        if kind == 'image':
            valid = data.startswith(PNG_MAGIC)
        else:
            try:
                data.decode('utf-8')
                valid = True
            except UnicodeDecodeError:
                valid = False
        if not valid:
            self.reply(415, {'error': 'Expected %s' % CLIPBOARD_TYPES[kind]})
            return
        try:
            write_clipboard(kind, data)
        except (OSError, subprocess.SubprocessError):
            self.reply(500, {'error': 'Could not set the clipboard'})
            return
        self.reply(200, {})

    def do_GET(self):
        if not self.authorized():
            return
        kind = self.clipboard_kind()
        if kind is not None:
            if kind:
                self.get_clipboard(kind)
            return
        if urlsplit(self.path).path == '/files':
            with os.scandir(self.server.directory) as entries:
                files = [{'name': e.name,
                          'size': e.stat(follow_symlinks=False).st_size}
                         for e in entries
                         if valid_name(e.name)
                         and e.is_file(follow_symlinks=False)]
            self.reply(200, {'files': sorted(files, key=lambda f: f['name'])})
            return
        name = self.file_name()
        if name is None:
            return
        path = os.path.join(self.server.directory, name)
        try:
            # Never follow symlinks out of the shared directory
            fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        except OSError:
            self.reply(404, {'error': 'Not found'})
            return
        with os.fdopen(fd, 'rb') as f:
            info = os.fstat(f.fileno())
            if not stat.S_ISREG(info.st_mode):
                self.reply(404, {'error': 'Not found'})
                return
            self.send_response(200)
            self.send_header('Content-Type', 'application/octet-stream')
            self.send_header('Content-Length', str(info.st_size))
            self.send_header('Content-Disposition',
                             "attachment; filename*=UTF-8''" + quote(name))
            self.end_headers()
            shutil.copyfileobj(f, self.wfile, CHUNK)

    def do_PUT(self):
        if not self.authorized():
            return
        kind = self.clipboard_kind()
        if kind is False:
            return
        if kind is None:
            name = self.file_name()
            if name is None:
                return
        try:
            length = int(self.headers.get('Content-Length', ''))
        except ValueError:
            length = -1
        if length < 0:
            self.reply(411, {'error': 'Content-Length required'})
            return
        if kind:
            self.put_clipboard(kind, length)
            return
        if length > self.server.max_size:
            self.reply(413, {'error': 'File too large'})
            return

        # Upload to a hidden temporary file, then publish it atomically
        fd, temp = tempfile.mkstemp(prefix='.upload-',
                                    dir=self.server.directory)
        try:
            with os.fdopen(fd, 'wb') as f:
                # mkstemp() is owner only; use normal file permissions
                os.fchmod(f.fileno(), 0o666 & ~self.server.umask)
                while length > 0:
                    data = self.rfile.read(min(CHUNK, length))
                    if not data:
                        return  # Client went away
                    f.write(data)
                    length -= len(data)
            try:
                # Fails if the target already exists
                os.link(temp, os.path.join(self.server.directory, name))
            except FileExistsError:
                self.reply(409, {'error': 'File already exists'})
                return
            self.reply(201, {'name': name})
        except OSError as e:
            self.reply(500, {'error': e.strerror or 'Write failed'})
        finally:
            os.unlink(temp)


def main():
    parser = argparse.ArgumentParser(description=__doc__.split('\n')[0])
    parser.add_argument('directory', help='directory to share')
    parser.add_argument('--host', default='127.0.0.1')
    parser.add_argument('--port', type=int, default=6081)
    parser.add_argument('--origin', action='append',
                        help='allowed noVNC page origin (repeatable, default '
                             'port 6080 on localhost and 127.0.0.1)')
    parser.add_argument('--clipboard', action='store_true',
                        help='also allow reading and writing the clipboard')
    parser.add_argument('--max-size', type=int, default=512,
                        help='largest upload in MiB (default 512)')
    args = parser.parse_args()
    if not os.path.isdir(args.directory):
        parser.error('not a directory: ' + args.directory)

    server = ThreadingHTTPServer((args.host, args.port), Handler)
    server.umask = os.umask(0)
    os.umask(server.umask)
    server.directory = os.path.abspath(args.directory)
    server.origins = args.origin or ['http://localhost:6080',
                                     'http://127.0.0.1:6080']
    server.clipboard = args.clipboard
    server.max_size = args.max_size * 1024 * 1024
    server.token = (os.environ.get('NOVNC_FILE_TOKEN')
                    or secrets.token_urlsafe(24))
    print('Sharing %s on http://%s:%d' %
          (server.directory, args.host, args.port))
    print('Access token: ' + server.token, flush=True)
    server.serve_forever()


if __name__ == '__main__':
    main()
