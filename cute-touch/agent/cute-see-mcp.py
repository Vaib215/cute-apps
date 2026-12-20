#!/usr/bin/env python3
"""A tiny MCP server (stdio) with one tool, `see`: runs `cute-desktop see [screen]` and returns the
tagged screenshot as an image plus the look text, so the model sees the screen in one step.
Uses the caller's CUTE_DESKTOP_WORKER, so ids match that worker's other cute-desktop calls."""
import base64, json, os, subprocess, sys

CUTE = os.environ.get("CUTE_DESKTOP", os.path.expanduser("~/.local/bin/cute-desktop"))
TOOL = {
    "name": "see",
    "description": ("Look at the screen: a screenshot of the current app's window (or the whole screen) with each "
                    "element's number drawn on it as a pink tag, plus the look text. The numbers work with cute-desktop "
                    "click/type/etc. Use it when the look text isn't enough: pictures, colours, layout, charts, canvas "
                    "or game windows, or to check that something looks right. Costs more than look; don't use it every step."),
    "inputSchema": {"type": "object", "properties": {
        "screen": {"type": "boolean", "description": "the whole screen instead of one app window"},
        "app": {"type": "string", "description": "which app (default: the one you used last)"}}},
}


def reply(id_, result=None, error=None):
    msg = {"jsonrpc": "2.0", "id": id_}
    if error:
        msg["error"] = error
    else:
        msg["result"] = result
    sys.stdout.write(json.dumps(msg) + "\n")
    sys.stdout.flush()


def see(args):
    cmd = [CUTE, "see"] + (["screen"] if args.get("screen") else []) + (["--app", args["app"]] if args.get("app") else [])
    p = subprocess.run(cmd, capture_output=True, text=True, timeout=30)
    out = (p.stdout or p.stderr).strip()
    first, _, rest = out.partition("\n")
    if p.returncode != 0 or not first.startswith("screenshot "):
        return {"content": [{"type": "text", "text": out}], "isError": p.returncode != 0}
    path = first.split(" ")[1]
    with open(path, "rb") as f:
        data = base64.b64encode(f.read()).decode()
    return {"content": [{"type": "image", "data": data, "mimeType": "image/jpeg"},
                        {"type": "text", "text": rest}]}


for line in sys.stdin:
    try:
        m = json.loads(line)
    except json.JSONDecodeError:
        continue
    method, id_ = m.get("method"), m.get("id")
    if id_ is None:
        continue  # notifications
    if method == "initialize":
        reply(id_, {"protocolVersion": m.get("params", {}).get("protocolVersion", "2025-06-18"),
                    "capabilities": {"tools": {}}, "serverInfo": {"name": "cute", "version": "1"}})
    elif method == "tools/list":
        reply(id_, {"tools": [TOOL]})
    elif method == "tools/call":
        params = m.get("params", {})
        if params.get("name") != "see":
            reply(id_, error={"code": -32602, "message": "unknown tool"})
            continue
        try:
            reply(id_, see(params.get("arguments") or {}))
        except Exception as e:
            reply(id_, {"content": [{"type": "text", "text": "error: %s" % e}], "isError": True})
    elif method == "ping":
        reply(id_, {})
    else:
        reply(id_, error={"code": -32601, "message": "method not found"})
