#!/usr/bin/env python3
"""cute-agent: a voice-steerable computer-use agent service for Cute Touch.

Runs the Claude Code CLI headless (stream-json in/out) in this folder (CLAUDE.md here is its persona),
letting it drive the Mac only through `cute-desktop`. The menu-bar app talks to it over HTTP:

  POST /task  {"text": ...}   start a task (hard-stops a running one)   -> {"session": id}
  POST /steer {"text": ...}   say something mid-task (injected at the next step boundary)
  POST /stop                  hard stop: kill claude + cute-desktop children, clear drawings
  GET  /events                Server-Sent Events, one JSON object per event
  GET  /health

Env: CUTE_AGENT_CLAUDE (launcher, default "claude"), CUTE_AGENT_MODEL (default claude-haiku-5-5),
CUTE_AGENT_PORT (8790), CUTE_AGENT_EFFORT (low; "" to omit), CUTE_AGENT_MAX_TURNS (40),
CUTE_AGENT_STEER (auto|inject|interrupt, default auto), CUTE_DESKTOP_WORKER (voice), CUTE_AGENT_IDLE_SECS (120: keep a finished
session's process alive this long), CUTE_AGENT_RESUME_SECS (600: a /steer this soon after a stop or
exit resumes the same conversation), CUTE_AGENT_WORKERS (3 parallel tasks at most),
CUTE_AGENT_WORKDIR (this folder), CUTE_AGENT_LOGS (~/Library/Logs/Cute Touch/voice), CUTE_DESKTOP (path),
CUTE_AGENT_APP_PID (set by Cute Touch when it starts us: leave when that app is gone, or when nobody has
used us for CUTE_AGENT_RESUME_SECS; without it we run until told to stop).
Cute Touch ships this inside the app (Contents/Resources/agent) with cute-desktop in Contents/Helpers.
Run: python3 -I cute-agent.py
"""
import json, os, queue, re, shlex, shutil, signal, subprocess, sys, threading, time, uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HOME = os.path.expanduser("~")
HERE = os.path.dirname(os.path.realpath(__file__))
WORKDIR = os.environ.get("CUTE_AGENT_WORKDIR", HERE)
LOGDIR = os.environ.get("CUTE_AGENT_LOGS", os.path.join(HOME, "Library/Logs/Cute Touch/voice"))


def find_cute():
    """The cute-desktop next to us in the app bundle, else an installed one."""
    for p in (os.environ.get("CUTE_DESKTOP"), os.path.join(HERE, "..", "..", "Helpers", "cute-desktop"),
              os.path.join(HOME, ".local/bin/cute-desktop")):
        if p and os.access(p, os.X_OK):
            return os.path.realpath(p)
    return shutil.which("cute-desktop") or "cute-desktop"


CUTE = find_cute()
CLAUDE = shlex.split(os.environ.get("CUTE_AGENT_CLAUDE", "claude"))
MODEL = os.environ.get("CUTE_AGENT_MODEL", "claude-haiku-5-5")
EFFORT = os.environ.get("CUTE_AGENT_EFFORT", "low")
PORT = int(os.environ.get("CUTE_AGENT_PORT", "8790"))
MAX_TURNS = os.environ.get("CUTE_AGENT_MAX_TURNS", "40")
STEER_MODE = os.environ.get("CUTE_AGENT_STEER", "auto")
IDLE_SECS = float(os.environ.get("CUTE_AGENT_IDLE_SECS", "120"))
RESUME_SECS = float(os.environ.get("CUTE_AGENT_RESUME_SECS", "600"))
STEER_WRAP = ('The user just said (while you were working): "{}". '
              'Adjust your plan; the screen may have changed — look first if unsure.')
AFTER_WRAP = ('The user just said (after you {}): "{}". '
              'The screen may have changed — look first if unsure.')
# `see`: a screenshot tool (tagged with element numbers) returned as an image in one step.
MCP_CONFIG = json.dumps({"mcpServers": {"cute": {"command": sys.executable,
                                                 "args": ["-I", os.path.join(HERE, "cute-see-mcp.py")]}}})
APP_PID = int(os.environ.pop("CUTE_AGENT_APP_PID", "0"))   # pop: only for us, not for claude and what it starts
# Keep the PATH the launcher and Bash tool need even under `python3 -I`.
ENV = dict(os.environ, CLAUDE_CODE_DISABLE_AUTO_MEMORY="1")
# Own cute-desktop worker: separate element-id state + cursor colour; focus is serialized system-wide.
ENV["CUTE_DESKTOP_WORKER"] = os.environ.get("CUTE_DESKTOP_WORKER", "voice")
ENV["CUTE_DESKTOP"] = CUTE
# The model calls `cute-desktop …` through Bash: put ours first on PATH. Claude Code's installer uses ~/.local/bin.
ENV["PATH"] = os.pathsep.join([os.path.dirname(CUTE), os.path.join(HOME, ".local/bin"), "/opt/homebrew/bin",
                               "/usr/local/bin", ENV.get("PATH", "/usr/bin:/bin")])
NO_CLAUDE = ("Voice commands need Claude Code. Install it from claude.com/claude-code, "
             "then run `claude` once in Terminal to sign in.")


def now():
    return time.time()


LEAVING = threading.Event()   # set once, when we start to quit: from then on no new claude, no new requests


def app_gone():
    """Has the app that started us quit or died? We are its child, and an orphan gets a new parent.
    (Looking its pid up instead could find another process that was given the same number.)"""
    return bool(APP_PID) and os.getppid() != APP_PID


# ---------------------------------------------------------------- events (SSE fan-out)
class Bus:
    def __init__(self):
        self.lock = threading.Lock()
        self.clients = set()
        self.last_status = {"type": "status", "state": "idle", "t": now()}

    def emit(self, ev):
        ev.setdefault("t", round(now(), 3))
        if ev["type"] == "status":
            self.last_status = ev
        with self.lock:
            for q in list(self.clients):
                q.put(ev)

    def subscribe(self):
        q = queue.Queue()
        with self.lock:
            self.clients.add(q)
        return q

    def unsubscribe(self, q):
        with self.lock:
            self.clients.discard(q)


BUS = Bus()


# ---------------------------------------------------------------- process helpers
def descendants(root):
    """All live descendant pids of root (via one ps call)."""
    try:
        out = subprocess.run(["ps", "-axo", "pid=,ppid="], capture_output=True, text=True, timeout=2).stdout
    except Exception:
        return []
    kids = {}
    for line in out.split("\n"):
        parts = line.split()
        if len(parts) == 2:
            kids.setdefault(int(parts[1]), []).append(int(parts[0]))
    res, stack = [], [root]
    while stack:
        for c in kids.get(stack.pop(), []):
            res.append(c)
            stack.append(c)
    return res


def kill_pids(pids, sig=signal.SIGKILL):
    for p in pids:
        try:
            os.kill(p, sig)
        except OSError:
            pass


def first_line(s):
    for line in (s or "").split("\n"):
        if line.strip():
            return line.strip()[:200]
    return ""


def tool_text(content):
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(c.get("text", "") for c in content if isinstance(c, dict))
    return ""


def final_line(text):
    lines = [l.strip() for l in (text or "").split("\n") if l.strip()]
    for l in reversed(lines):
        if l.startswith("DONE:") or l.startswith("FAILED:"):
            return l
    return lines[-1] if lines else ""


# ---------------------------------------------------------------- shared conversation
# Every worker runs its own Claude conversation. So none of them misses what was said to the others
# ("also send it to Mom"), each message to a worker starts with the turns it hasn't seen yet.
SHARED = []            # [(worker, "user"|"assistant", text)]
SHARED_LOCK = threading.Lock()


def shared_add(worker, role, text):
    if text:
        with SHARED_LOCK:
            SHARED.append((worker, role, text.strip()[:400]))


def shared_missed(agent):
    """What other workers heard and said since this one last got a message (newest 8 lines)."""
    with SHARED_LOCK:
        new = [e for e in SHARED[agent.seen:] if e[0] != agent.name]
        agent.seen = len(SHARED)
    if not new:
        return ""
    lines = ['%s: "%s"' % ("User" if r == "user" else "Assistant", t) for _, r, t in new[-8:]]
    return ("(Background only: another assistant running alongside you handled or is handling these. "
            "Don't redo them; use them only to understand references like \"it\" or \"that\".\n"
            + "\n".join(lines) + ")\n\nYour task:\n")


# ---------------------------------------------------------------- the agent
class Agent:
    def __init__(self, name="voice"):
        self.name = name            # cute-desktop worker: own element ids + cursor colour
        self.env = dict(ENV, CUTE_DESKTOP_WORKER=name)
        self.last_used = 0.0
        self.asked = False          # its last reply was a question (the next answer goes here)
        self.seen = 0               # how much of SHARED this worker has been shown
        self.lock = threading.RLock()
        self.proc = None            # current claude Popen (None when no live process)
        self.spare = None           # warm claude process waiting for the next task
        self.gen = 0                # bumps on every spawn/kill so stale reader threads go quiet
        self.session = None         # our session id (log file name)
        self.claude_sid = None      # Claude Code session id, for --resume
        self.logf = None
        self.state = "idle"         # thinking | acting | idle | stopped
        self.busy = False           # a turn is in progress
        self.pending = []           # [(text, sent_at, kind)] sent but not yet consumed (replayed)
        self.tools = {}             # tool_use_id -> (cmd, started_at)
        self.steer_heard_at = None  # for reaction timing
        self.resend = None          # interrupt-mode steer waiting for the interrupt to land
        self.ended_at = 0.0         # when the last process went away (for resume window)
        self.idle_timer = None
        self.req = 0
        self.steer_sent_at = 0.0
        self.stopping = False
        self._stop_waiter = threading.Event()

    # -- logging
    def log(self, kind, **kw):
        if not self.logf:
            return
        rec = {"ts": round(now(), 3), "time": time.strftime("%Y-%m-%dT%H:%M:%S"), "kind": kind}
        rec.update(kw)
        try:
            self.logf.write(json.dumps(rec, ensure_ascii=False) + "\n")
            self.logf.flush()
        except Exception:
            pass

    def emit(self, ev):
        ev.setdefault("worker", self.name)
        BUS.emit(ev)

    def set_state(self, state, **kw):
        if state != self.state or kw:
            self.state = state
            self.emit(dict({"type": "status", "state": state, "session": self.session}, **kw))

    # -- process lifecycle
    def _args(self, resume=None):
        args = CLAUDE + ["-p", "--input-format", "stream-json", "--output-format", "stream-json",
                         "--verbose", "--replay-user-messages", "--model", MODEL,
                         "--tools", "Bash", "--allowedTools", "Bash(cute-desktop:*)", "mcp__cute__see",
                         "--strict-mcp-config", "--mcp-config", MCP_CONFIG,
                         "--permission-mode", "dontAsk", "--max-turns", MAX_TURNS]
        if EFFORT:
            args += ["--effort", EFFORT]
        if resume:
            args += ["--resume", resume]
        return args

    def _launch(self, args):
        """Start a claude. Caller holds the lock, so shutdown() sees every process we start."""
        if LEAVING.is_set():
            raise RuntimeError("quitting")
        exe = shutil.which(args[0], path=ENV["PATH"])
        if not exe:
            raise RuntimeError(NO_CLAUDE)
        args = [exe] + args[1:]
        return subprocess.Popen(args, cwd=WORKDIR, env=self.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, start_new_session=True, text=True, bufsize=1)

    # A warm spare claude process (already started, waiting for its first message) saves
    # ~0.7-1 s of CLI startup on each new task. CUTE_AGENT_WARM=0 turns it off.
    def _refill_spare(self):
        if os.environ.get("CUTE_AGENT_WARM", "1") == "0" or self.name != "voice":
            return  # only the main worker keeps a warm spare; parallel ones start cold (~0.7 s)
        def go():
            time.sleep(0.3)
            with self.lock:
                if self.spare and self.spare.poll() is None:
                    return
                try:
                    self.spare = self._launch(self._args())
                except Exception:
                    self.spare = None   # reported when a task needs it
        threading.Thread(target=go, daemon=True).start()

    def _spawn(self, resume=None):
        args = self._args(resume)
        proc = None
        if not resume and self.spare and self.spare.poll() is None:
            proc, self.spare = self.spare, None
            warm = True
        else:
            warm = False
            proc = self._launch(args)
        self.gen += 1
        gen = self.gen
        self.proc = proc
        self.pending, self.tools, self.resend = [], {}, None
        self.log("spawn", argv=args, pid=self.proc.pid, resume=resume, warm=warm)
        if not resume:
            self._refill_spare()
        threading.Thread(target=self._reader, args=(self.proc, gen), daemon=True).start()
        threading.Thread(target=self._errreader, args=(self.proc, gen), daemon=True).start()

    def _send(self, obj):
        try:
            self.proc.stdin.write(json.dumps(obj) + "\n")
            self.proc.stdin.flush()
            return True
        except Exception as e:
            self.log("send_error", error=str(e))
            return False

    # Haiku at low effort drifts into long replies; a short reminder on every turn keeps them spoken-length.
    REPLY_HINT = os.environ.get("CUTE_AGENT_REPLY_HINT",
                                "\n\n(End with DONE:/FAILED: + a short on-screen reply; a question must end with ?)")

    def _send_user(self, text, kind):
        if self.REPLY_HINT and self.REPLY_HINT.strip() not in text:
            text = text + self.REPLY_HINT
        if kind != "resend":
            text = shared_missed(self) + text
        self.pending.append((text, now(), kind))
        self.busy = True
        self._cancel_idle()
        ok = self._send({"type": "user", "message": {"role": "user", "content": text},
                         "parent_tool_use_id": None, "session_id": self.claude_sid or ""})
        if not ok:
            self.emit({"type": "error", "text": "could not reach the agent process", "session": self.session})
        return ok

    def _open_log(self, session):
        os.makedirs(LOGDIR, exist_ok=True)
        if self.logf:
            try:
                self.logf.close()
            except Exception:
                pass
        self.logf = open(os.path.join(LOGDIR, session + ".jsonl"), "a", encoding="utf-8")

    def _cancel_idle(self):
        if self.idle_timer:
            self.idle_timer.cancel()
            self.idle_timer = None

    def _arm_idle(self):
        self._cancel_idle()
        gen = self.gen
        t = threading.Timer(IDLE_SECS, self._idle_expire, args=(gen,))
        t.daemon = True
        self.idle_timer = t
        t.start()

    def _idle_expire(self, gen):
        with self.lock:
            if gen != self.gen or self.busy or not self.proc:
                return
            self.log("idle_exit")
            self._kill(graceful=True)

    def _kill(self, graceful=False):
        """Kill claude and everything under it. Caller holds the lock. Returns pids killed."""
        p = self.proc
        if not p:
            return []
        self.gen += 1  # silence its reader
        self.proc = None
        self._cancel_idle()
        killed = []
        if graceful:
            try:
                p.stdin.close()
                p.wait(timeout=5)
            except Exception:
                pass
        if p.poll() is None or descendants(p.pid):
            try:
                os.killpg(p.pid, signal.SIGSTOP)  # freeze: no new children while we sweep
            except OSError:
                pass
            kids = descendants(p.pid)
            kill_pids(kids)
            killed += kids
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except OSError:
                pass
            kill_pids([p.pid])
            killed.append(p.pid)
            kill_pids(descendants(p.pid))  # anything that slipped in
        for f in (p.stdin, p.stdout, p.stderr):
            try:
                f.close()
            except Exception:
                pass
        try:
            p.wait(timeout=2)
        except Exception:
            pass
        self.ended_at = now()
        self.busy = False
        self.pending, self.tools = [], {}
        return killed

    # -- public operations (called from HTTP threads)
    def task(self, text):
        with self.lock:
            if self.proc and self.busy:
                self._hard_stop(reason="new task")
            elif self.proc:
                self.log("idle_exit", reason="new task")
                self._kill()  # finished session idling for steers: retire it quietly
            self.session = time.strftime("%Y%m%d-%H%M%S-") + uuid.uuid4().hex[:6]
            self.claude_sid = None
            self._open_log(self.session)
            self.log("task", text=text, model=MODEL, launcher=CLAUDE)
            self._spawn()
            self.emit({"type": "task", "text": text, "session": self.session})
            self.set_state("thinking")
            self._send_user(text, "task")
            return self.session

    def steer(self, text):
        with self.lock:
            if self.stopping:
                return {"session": self.session, "mode": "ignored (stopping)"}
            if self.proc and self.proc.poll() is None:
                if self.busy:
                    msg = STEER_WRAP.format(text)
                    mode = STEER_MODE
                    if mode == "auto":
                        # A tool is running: an injected message is read right after its result.
                        # The model is generating: cut that generation so it rethinks with the steer.
                        mode = "inject" if self.tools else "interrupt"
                    if mode == "interrupt":
                        self.resend = msg
                        self._send({"type": "control_request", "request_id": "int-%d" % self._rid(),
                                    "request": {"subtype": "interrupt"}})
                        mode = "interrupt"
                    else:
                        self._send_user(msg, "steer")
                        mode = "inject"
                else:
                    msg = AFTER_WRAP.format("finished", text)
                    self.set_state("thinking")
                    self._send_user(msg, "steer")
                    mode = "new-turn"
            elif self.claude_sid and now() - self.ended_at < RESUME_SECS:
                self._spawn(resume=self.claude_sid)
                msg = AFTER_WRAP.format("stopped" if self.state == "stopped" else "finished", text)
                self.set_state("thinking")
                self._send_user(msg, "steer")
                mode = "resume"
            else:
                return {"session": self.task(text), "mode": "new-task"}
            self.steer_sent_at = now()
            self.log("steer", text=text, mode=mode, sent=msg)
            self.emit({"type": "steer", "text": text, "mode": mode, "session": self.session})
            return {"session": self.session, "mode": mode}

    def stop(self):
        with self.lock:
            return self._hard_stop(reason="stop")

    def _rid(self):
        self.req += 1
        return self.req

    def _hard_stop(self, reason):
        t0 = now()
        p = self.proc
        killed = []
        if p:
            # Ask politely first so the transcript records the interrupt, but don't wait long.
            if p.poll() is None:
                try:
                    os.killpg(p.pid, signal.SIGSTOP)
                except OSError:
                    pass
                kids = descendants(p.pid)       # bash + cute-desktop (+ guide waits)
                kill_pids(kids)
                killed += kids
                try:
                    os.killpg(p.pid, signal.SIGCONT)
                except OSError:
                    pass
                self._send({"type": "control_request", "request_id": "stop-%d" % self._rid(),
                            "request": {"subtype": "interrupt"}})
                # Wait (briefly) for the turn's result so the transcript is clean for --resume.
                # The reader sets this event without taking the lock we hold.
                self._stop_waiter.clear()
                self.stopping = True
                self.gen += 1  # from here on nothing this process prints is reported
                self.lock.release()
                try:
                    self._stop_waiter.wait(0.1)
                finally:
                    self.lock.acquire()
                    self.stopping = False
            killed += self._kill()
        latency = round((now() - t0) * 1000)
        self.log("stop", reason=reason, latency_ms=latency, killed=killed)
        self.emit({"type": "stopped", "reason": reason, "latency_ms": latency, "session": self.session})
        self.set_state("stopped")
        threading.Thread(target=lambda: subprocess.run([CUTE, "clear"], env=self.env, capture_output=True,
                                                       timeout=10), daemon=True).start()
        return {"stopped": True, "latency_ms": latency, "killed": len(killed)}

    def health(self):
        with self.lock:
            p = self.proc
            return {"worker": self.name, "state": self.state, "session": self.session, "claude_session": self.claude_sid,
                    "pid": p.pid if p and p.poll() is None else None, "busy": self.busy, "model": MODEL,
                    "server_pid": os.getpid(), "clients": len(BUS.clients)}

    # -- stream-json reader
    def _errreader(self, p, gen):
        for line in p.stderr:
            with self.lock:
                if gen == self.gen:
                    self.log("stderr", text=line.rstrip("\n"))

    def _reader(self, p, gen):
        for line in p.stdout:
            try:
                o = json.loads(line)
            except Exception:
                continue
            if o.get("type") == "result":
                self._stop_waiter.set()
            with self.lock:
                if gen != self.gen:
                    continue  # stale process (being stopped): drain, but don't report
                self._handle(o)
        with self.lock:
            if gen != self.gen:
                return
            rc = p.poll()
            was_busy = self.busy
            self.proc = None
            self.ended_at = now()
            self.busy = False
            self._cancel_idle()
            self.log("exit", code=rc)
            if was_busy:
                self.emit({"type": "error", "text": "agent process exited (code %s)" % rc, "session": self.session})
            self.set_state("idle")

    def _handle(self, o):
        t = o.get("type")
        if t == "system" and o.get("subtype") == "init":
            self.claude_sid = o.get("session_id") or self.claude_sid
            self.log("init", claude_session=self.claude_sid, model=o.get("model"))
        elif t == "user":
            content = o.get("message", {}).get("content")
            if isinstance(content, list) and any(c.get("type") == "tool_result" for c in content if isinstance(c, dict)):
                for c in content:
                    if c.get("type") != "tool_result":
                        continue
                    cmd, started = self.tools.pop(c.get("tool_use_id"), ("?", now()))
                    out = tool_text(c.get("content"))
                    summary = first_line(out)
                    ms = round((now() - started) * 1000)
                    self.log("step", cmd=cmd, output=out, is_error=bool(c.get("is_error")), ms=ms)
                    self.emit({"type": "step", "cmd": cmd, "summary": summary, "error": bool(c.get("is_error")),
                              "ms": ms, "session": self.session})
                if not self.tools and self.busy:
                    self.set_state("thinking")
            else:
                text = tool_text(content)
                for i, (pt, sent, kind) in enumerate(self.pending):
                    if pt == text:
                        del self.pending[i]
                        if kind == "steer":
                            ms = round((now() - sent) * 1000)
                            self.steer_heard_at = now()
                            self.log("steer_heard", ms=ms)
                            self.emit({"type": "heard", "ms": ms, "session": self.session})
                        break
        elif t == "assistant":
            for c in o.get("message", {}).get("content", []):
                ct = c.get("type")
                if ct == "text" and c.get("text", "").strip():
                    full = c["text"].strip()
                    self.log("assistant_text", text=full)
                    say = "\n".join(l for l in full.split("\n")
                                    if not l.strip().startswith(("DONE:", "FAILED:"))).strip()
                    if say:
                        self.emit({"type": "say", "text": say, "session": self.session})
                    self._react()
                elif ct == "tool_use":
                    inp = c.get("input") or {}
                    cmd = inp.get("command", json.dumps(inp))
                    self.tools[c.get("id")] = (cmd, now())
                    self.log("tool_use", cmd=cmd, tool=c.get("name"), description=inp.get("description"))
                    self._react()
                    self.set_state("acting", cmd=cmd)
        elif t == "result":
            self.claude_sid = o.get("session_id") or self.claude_sid
            text = o.get("result") or ""
            interrupted = o.get("subtype") == "error_during_execution"
            self.log("result", subtype=o.get("subtype"), text=text, is_error=o.get("is_error"),
                     cost_usd=o.get("total_cost_usd"), num_turns=o.get("num_turns"), duration_ms=o.get("duration_ms"))
            if self.resend:  # interrupt-mode steer: the turn is cut, now send the instruction
                msg, self.resend = self.resend, None
                self._send_user(msg, "steer")
                return
            if self.pending:  # a message is queued; the CLI starts another turn for it
                return
            self.busy = False
            self.tools = {}
            if o.get("is_error") and not interrupted:
                self.emit({"type": "error", "text": text or o.get("subtype"), "session": self.session})
            else:
                line = final_line(text)
                self.asked = line.rstrip().endswith("?")
                shared_add(self.name, "assistant", line.split(":", 1)[-1] if line.startswith(("DONE:", "FAILED:")) else line)
                self.emit({"type": "done", "text": line, "ok": not line.startswith("FAILED:"),
                          "session": self.session})
            self.log("done", text=final_line(text))
            self.set_state("idle")
            self._arm_idle()

    def _react(self):
        if self.steer_heard_at:
            ms = round((now() - self.steer_sent_at) * 1000)
            self.log("steer_reaction", ms=ms)
            self.emit({"type": "reacted", "ms": ms, "session": self.session})
            self.steer_heard_at = None

    def shutdown(self):
        with self.lock:
            if self.spare and self.spare.poll() is None:
                try: os.killpg(self.spare.pid, signal.SIGKILL)
                except Exception: pass
            cut_short = self.busy
            if self.proc:
                self._kill()
        if cut_short:   # don't leave its drawings on the screen
            try: subprocess.run([CUTE, "clear"], env=self.env, capture_output=True, timeout=2)
            except Exception: pass


# ---------------------------------------------------------------- workers
# One conversation per worker. Something said while a task runs steers it, unless it starts with
# "also / meanwhile / at the same time / in parallel / in the background…": that starts another worker
# (voice2, voice3: own Claude process, own cursor colour) so two tasks run side by side.
MAX_WORKERS = int(os.environ.get("CUTE_AGENT_WORKERS", "3"))
PARALLEL_RE = re.compile(r"^\W*(?:and\s+|also\s+|ok\s+|okay\s+)*(?:also|meanwhile|at the same time|in parallel|parallelly|"
                         r"simultaneously|separately|side by side|in the background|while (?:that|you(?:'re| are)? doing that|it)\b[^,]*,?)\b",
                         re.I)
ALSO_RE = re.compile(r"\b(at the same time|in parallel|parallelly|simultaneously|in the background|meanwhile)\b", re.I)


class Workers:
    def __init__(self):
        self.lock = threading.Lock()
        self.agents = [Agent("voice")]
        self.current = self.agents[0]

    @staticmethod
    def is_parallel(text):
        return bool(PARALLEL_RE.search(text) or ALSO_RE.search(text))

    def busy(self):
        return [a for a in self.agents if a.busy]

    def _free(self):
        """An idle worker for a parallel task (making one if allowed), or None."""
        for a in self.agents:
            if not a.busy and a is not self.current:
                return a
        if len(self.agents) < MAX_WORKERS:
            a = Agent("voice%d" % (len(self.agents) + 1))
            self.agents.append(a)
            return a
        return None

    def _target(self):
        """Where a plain follow-up goes: a worker waiting for an answer, else the last one used."""
        asking = [a for a in self.agents if a.asked and not a.busy]
        if asking:
            return max(asking, key=lambda a: a.last_used)
        return self.current

    def route(self, text, kind):
        res = self._route(text, kind)
        shared_add(res.get("worker", "voice"), "user", text)
        with SHARED_LOCK:   # the target heard this one itself
            for a in self.agents:
                if a.name == res.get("worker"):
                    a.seen = len(SHARED)
        return res

    def _route(self, text, kind):
        with self.lock:
            par = self.busy() and self.is_parallel(text)
            a = self._free() if par else None
            if a is None:
                a = self._target() if kind == "steer" else self.current
            a.last_used = now()
            a.asked = False
            self.current = a
        if par and a is not None and not a.busy:
            return dict(a.steer(text) if a.claude_sid else {"session": a.task(text), "mode": "new-task"},
                        worker=a.name, parallel=True)
        res = a.steer(text) if kind == "steer" else {"session": a.task(text)}
        return dict(res, worker=a.name)

    def stop(self, name=None):
        out = []
        for a in list(self.agents):
            if name is None or a.name == name:
                out.append(a.stop())
        return {"stopped": True, "workers": len(out)}

    def health(self):
        hs = [a.health() for a in self.agents]
        return {"ok": True, "model": MODEL, "server_pid": os.getpid(), "clients": len(BUS.clients),
                "busy": any(h["busy"] for h in hs), "current": self.current.name, "workers": hs}

    def shutdown(self):
        for a in self.agents:
            a.shutdown()


WORKERS = Workers()
AGENT = WORKERS.agents[0]


# ---------------------------------------------------------------- HTTP
class Server(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, *args):
        super().__init__(*args)
        self.gate = threading.RLock()
        self.open = 0                   # requests being answered; the app's /events is one for a whole session
        self.used = time.monotonic()    # stands still while the Mac sleeps, so waking up doesn't end a conversation

    def enter(self):
        """Take a request, unless we're leaving: it's dropped unread then, and the app sends it to the next runner."""
        with self.gate:
            if LEAVING.is_set() or app_gone():
                return False
            self.open += 1
            return True

    def leave(self):
        with self.gate:
            self.open -= 1
            self.used = time.monotonic()

    def service_actions(self):
        """serve_forever calls this twice a second. We and the warm claude hold ~75 MB: give it back when the app
        is gone, or when it's too late for a follow-up. The app starts a new runner when it needs one."""
        if not APP_PID:
            return
        with self.gate:
            if self.open or any(a.busy or a.proc for a in list(WORKERS.agents)):
                self.used = time.monotonic()
            if not app_gone() and time.monotonic() - self.used < RESUME_SECS + 1:   # + 1: we only look now and then
                return
            LEAVING.set()   # with the gate held: a request is either answered or never taken
        self.quit()

    def quit(self, *_):
        LEAVING.set()
        self.socket.close()   # first, so that a new runner can have the port at once
        WORKERS.shutdown()
        os._exit(0)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass

    def _json(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        if not n:
            return {}
        try:
            return json.loads(self.rfile.read(n) or b"{}")
        except Exception:
            return None

    def do_GET(self):
        self._answer(self._get)

    def do_POST(self):
        self._answer(self._post)

    def _answer(self, how):
        if not self.server.enter():
            self.close_connection = True
            return
        try:
            how()
        finally:
            self.server.leave()

    def _get(self):
        if self.path == "/health":
            return self._json(200, WORKERS.health())
        if self.path == "/events":
            return self._sse()
        self._json(404, {"error": "not found"})

    def _post(self):
        body = self._body()
        if body is None:
            return self._json(400, {"error": "bad json"})
        text = (body.get("text") or "").strip()
        try:
            if self.path == "/task":
                if not text:
                    return self._json(400, {"error": "text required"})
                return self._json(200, WORKERS.route(text, "task"))
            if self.path == "/steer":
                if not text:
                    return self._json(400, {"error": "text required"})
                return self._json(200, WORKERS.route(text, "steer"))
            if self.path == "/stop":
                return self._json(200, WORKERS.stop(body.get("worker")))
        except Exception as e:
            BUS.emit({"type": "error", "text": str(e)})
            return self._json(500, {"error": str(e)})
        self._json(404, {"error": "not found"})

    def _sse(self):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "keep-alive")
        self.end_headers()
        q = BUS.subscribe()
        try:
            self.wfile.write(("data: %s\n\n" % json.dumps(BUS.last_status)).encode())
            self.wfile.flush()
            while True:
                try:
                    ev = q.get(timeout=15)
                    self.wfile.write(("data: %s\n\n" % json.dumps(ev, ensure_ascii=False)).encode())
                except queue.Empty:
                    self.wfile.write(b": ping\n\n")
                self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError, OSError):
            pass
        finally:
            BUS.unsubscribe(q)
        self.close_connection = True


def main():
    os.makedirs(LOGDIR, exist_ok=True)
    srv = Server(("127.0.0.1", PORT), Handler)
    signal.signal(signal.SIGTERM, srv.quit)
    signal.signal(signal.SIGINT, srv.quit)
    signal.signal(signal.SIGHUP, srv.quit)
    AGENT._refill_spare()
    print("cute-agent on http://127.0.0.1:%d (model %s, launcher %s)" % (PORT, MODEL, " ".join(CLAUDE)), flush=True)
    try:
        srv.serve_forever()
    finally:
        WORKERS.shutdown()


if __name__ == "__main__":
    main()
