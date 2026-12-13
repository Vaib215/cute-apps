#!/usr/bin/env python3
"""A stand-in for `cutedisk serve`'s control socket (docs/control-api.md), for testing the
menu-bar app before the real daemon exists. Python 3 stdlib only.

    fakedaemon.py serve [--socket PATH] [--scenario cycle|synced|uploading|paused|offline|error]
    fakedaemon.py set STATE [--socket PATH] [--msg TEXT] [--gb N]   # drive a running fake

Run the app against it:

    CUTEDISK_SOCKET=/path/fd.sock CUTEDISK_BIN=tools/fake-cutedisk \
    CUTEDISK_CONFIG=/path/config.env "/Applications/Cute Disk.app/Contents/MacOS/CuteDisk"

STATE for `set`: synced, uploading (adds --gb GB of dirty data that drains at ~--mbps MB/s),
paused, resume, offline, online, error (--msg), clear, starting, stop (the fake exits, like
`cutedisk unmount`).

Besides the contract's endpoints it answers POST /_fake/<state>?msg=&gb= (what `set` uses).
"""
import argparse
import http.server
import json
import os
import socket
import socketserver
import sys
import threading
import time
import urllib.parse
from datetime import datetime, timezone

GB = 1 << 30


class Disk:
    def __init__(self, mbps):
        self.lock = threading.Lock()
        self.used = 12 * GB + 345 * (1 << 20)
        self.dirty = 0
        self.uploading = 0
        self.rate = 0.0
        self.mbps = mbps
        self.paused = False
        self.offline = False
        self.starting = False
        self.error = ""
        self.cache = 3 * GB + 200 * (1 << 20)
        self.packs = 42
        self.last_upload = None
        self.last_snapshot = None
        self.tick_at = time.monotonic()

    def tick(self):
        """Drains the upload queue: a 256 MB "pack" at a time, at roughly mbps."""
        now = time.monotonic()
        dt, self.tick_at = now - self.tick_at, now
        if self.paused or self.offline or self.error or self.starting:
            self.rate = 0.0
            return
        if self.uploading == 0 and self.dirty > 0:
            n = min(self.dirty, 256 << 20)
            self.dirty -= n
            self.uploading = n
        if self.uploading > 0:
            target = self.mbps * (1 << 20) * (0.85 + 0.3 * ((int(now) % 7) / 7))
            self.rate = target if self.rate == 0 else self.rate * 0.6 + target * 0.4
            self.uploading = max(0, self.uploading - int(self.rate * dt))
            if self.uploading == 0:
                self.packs += 1
                self.last_upload = stamp()
                if self.dirty == 0:
                    self.last_snapshot = stamp()
        else:
            self.rate = 0.0

    def state(self):
        if self.starting:
            return "starting"
        if self.error:
            return "error"
        if self.paused:
            return "paused"
        if self.offline:
            return "offline"
        if self.dirty + self.uploading > 0:
            return "uploading"
        return "synced"

    def status(self):
        with self.lock:
            self.tick()
            return {
                "version": "0.0.0-fake",
                "state": self.state(),
                "mounted": not self.starting,
                "mountpoint": os.path.expanduser("~/Cute Disk"),
                "used_bytes": self.used,
                "dirty_bytes": self.dirty,
                "uploading_bytes": self.uploading,
                "upload_rate_bps": round(self.rate),
                "download_rate_bps": 0,
                "cache_bytes": self.cache,
                "cache_max_bytes": 20 * GB,
                "packs": self.packs,
                "last_upload": self.last_upload,
                "last_snapshot": self.last_snapshot,
                "last_error": self.error,
            }

    def set(self, what, msg="", gb=1.2):
        with self.lock:
            self.tick()
            if what == "synced":
                self.dirty = self.uploading = 0
                self.error, self.paused, self.offline, self.starting = "", False, False, False
                self.last_upload = self.last_snapshot = stamp()
            elif what == "uploading":
                n = int(gb * GB)
                self.dirty += n
                self.used += n
            elif what == "paused":
                self.paused = True
            elif what == "resume":
                self.paused = False
            elif what == "offline":
                self.offline = True
            elif what == "online":
                self.offline = False
            elif what == "error":
                self.error = msg or "Telegram rejected the upload: FLOOD_WAIT (retrying in 30 s)"
            elif what == "clear":
                self.error = ""
            elif what == "starting":
                self.starting = True
            else:
                raise ValueError(f"unknown state {what!r}")


def stamp():
    return datetime.now(timezone.utc).astimezone().isoformat(timespec="seconds")


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    disk: Disk = None
    server_ref = None

    def address_string(self):  # unix sockets have no client address
        return "unix"

    def log_message(self, fmt, *args):
        sys.stderr.write("fakedaemon: " + (fmt % args) + "\n")

    def reply(self, code, obj):
        body = (json.dumps(obj) + "\n").encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")  # after Content-Length, like the real Go engine
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        if n:
            self.rfile.read(n)
        url = urllib.parse.urlparse(self.path)
        q = {k: v[0] for k, v in urllib.parse.parse_qs(url.query).items()}
        d = self.disk
        name = url.path.strip("/")
        if name == "status":
            return self.reply(200, d.status())
        if name == "pause":
            d.set("paused")
            return self.reply(200, d.status())
        if name == "resume":
            d.set("resume")
            return self.reply(200, d.status())
        if name == "sync":
            if d.paused:
                return self.reply(409, {"error": "uploads are paused"})
            # Blocks until everything dirty is uploaded, like the real one (sped up).
            deadline = time.monotonic() + 120
            with d.lock:
                saved = d.mbps
                d.mbps = max(d.mbps, 400)
            try:
                while time.monotonic() < deadline:
                    s = d.status()
                    if s["state"] in ("synced", "error", "offline", "paused"):
                        break
                    time.sleep(0.2)
                time.sleep(2)  # pin the index snapshot
                with d.lock:
                    d.last_snapshot = stamp()
            finally:
                with d.lock:
                    d.mbps = saved
            return self.reply(200, d.status())
        if name.startswith("_fake/"):
            what = name.split("/", 1)[1]
            if what == "stop":
                self.reply(200, d.status())
                threading.Thread(target=self.server_ref.shutdown).start()
                return
            try:
                d.set(what, q.get("msg", ""), float(q.get("gb", "1.2")))
            except ValueError as e:
                return self.reply(400, {"error": str(e)})
            return self.reply(200, d.status())
        return self.reply(404, {"error": f"no endpoint {name!r}"})

    def do_GET(self):
        self.reply(405, {"error": "use POST"})


class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


def scenario(disk, name, stop):
    """Scripted states for unattended runs."""
    if name != "cycle":
        if name != "synced":
            disk.set(name, gb=1.2)
        return
    steps = [("synced", 10), ("uploading", 45), ("paused", 10), ("resume", 12), ("offline", 10),
             ("online", 5), ("error", 12), ("clear", 5)]
    while not stop.is_set():
        for what, secs in steps:
            disk.set(what, gb=1.2)
            if stop.wait(secs):
                return


def serve(args):
    sock = args.socket
    if os.path.exists(sock):
        try:  # refuse to steal a live socket
            s = socket.socket(socket.AF_UNIX)
            s.connect(sock)
            s.close()
            sys.exit(f"fakedaemon: {sock} is in use")
        except OSError:
            os.unlink(sock)
    disk = Disk(args.mbps)
    Handler.disk = disk
    srv = Server(sock, Handler)
    os.chmod(sock, 0o600)
    Handler.server_ref = srv
    stop = threading.Event()
    threading.Thread(target=scenario, args=(disk, args.scenario, stop), daemon=True).start()
    print(f"fakedaemon: serving {sock} (scenario {args.scenario})", file=sys.stderr, flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        stop.set()
        srv.server_close()
        try:
            os.unlink(sock)
        except OSError:
            pass
    print("fakedaemon: stopped", file=sys.stderr)


def post(sock_path, path):
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(130)
    s.connect(sock_path)
    s.sendall(f"POST {path} HTTP/1.1\r\nHost: cutedisk\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".encode())
    data = b""
    while chunk := s.recv(65536):
        data += chunk
    s.close()
    head, _, body = data.partition(b"\r\n\r\n")
    return head.split(b"\r\n")[0].decode(), body.decode()


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("cmd", choices=["serve", "set", "get"])
    p.add_argument("state", nargs="?")
    p.add_argument("--socket", default=os.environ.get("CUTEDISK_SOCKET"))
    p.add_argument("--scenario", default="synced",
                   choices=["cycle", "synced", "uploading", "paused", "offline", "error", "starting"])
    p.add_argument("--mbps", type=float, default=4.5, help="fake upload speed in MB/s")
    p.add_argument("--msg", default="")
    p.add_argument("--gb", type=float, default=1.2)
    a = p.parse_args()
    if not a.socket:
        p.error("give --socket or set CUTEDISK_SOCKET")
    if a.cmd == "serve":
        serve(a)
    elif a.cmd == "get":
        print(*post(a.socket, "/status"), sep="\n")
    else:
        if not a.state:
            p.error("set needs a STATE")
        q = urllib.parse.urlencode({"msg": a.msg, "gb": a.gb})
        print(*post(a.socket, f"/_fake/{a.state}?{q}"), sep="\n")


if __name__ == "__main__":
    main()
