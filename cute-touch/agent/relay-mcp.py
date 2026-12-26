#!/usr/bin/env python3
"""MCP server (stdio) for the task worker: passes each tool call to Cute Touch over its private socket
(argv[1]). The app checks the call and runs it; nothing is decided here."""
import json, socket, sys

TOOLS = [
    {"name": "cute_desktop",
     "description": "Run one cute-desktop command on the user's Mac (or several joined with \"then\") and get the result and the screen as numbered lines.",
     "inputSchema": {"type": "object", "properties": {"command": {"type": "string", "description": "e.g. open Notes, or: click 5 then type 7 \"hi\" press return"}}, "required": ["command"]}},
    {"name": "see",
     "description": "Look at the current window as a picture, with element numbers drawn on it. For images, colours, charts and layout, or when look shows little.",
     "inputSchema": {"type": "object", "properties": {"screen": {"type": "boolean", "description": "the whole screen instead of the current window"}}}},
]


def call(tool, args):
    with socket.socket(socket.AF_UNIX) as s:
        s.connect(sys.argv[1])
        s.sendall((json.dumps({"tool": tool, "args": args}) + "\n").encode())
        buf = bytearray()
        while not buf.endswith(b"\n"):
            d = s.recv(1 << 16)
            if not d:
                break
            buf += d
    return json.loads(buf)


def reply(id_, result=None, error=None):
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": id_, **({"error": error} if error else {"result": result})}) + "\n")
    sys.stdout.flush()


for line in sys.stdin:
    try:
        m = json.loads(line)
    except json.JSONDecodeError:
        continue
    method, id_, params = m.get("method"), m.get("id"), m.get("params") or {}
    if id_ is None:
        continue
    if method == "initialize":
        reply(id_, {"protocolVersion": params.get("protocolVersion", "2025-06-18"), "capabilities": {"tools": {}}, "serverInfo": {"name": "mac", "version": "1"}})
    elif method == "tools/list":
        reply(id_, {"tools": TOOLS})
    elif method == "tools/call":
        try:
            r = call(params.get("name"), params.get("arguments") or {})
            content = [{"type": "text", "text": r.get("text", "")}]
            if r.get("jpeg"):
                content.insert(0, {"type": "image", "data": r["jpeg"], "mimeType": "image/jpeg"})
            reply(id_, {"content": content})
        except Exception as e:
            # The app may already have done it: don't invite a blind retry.
            reply(id_, {"content": [{"type": "text", "text": "unsure: lost contact with the app (%s). It may have been done; look before repeating." % e}], "isError": True})
    elif method == "ping":
        reply(id_, {})
    else:
        reply(id_, error={"code": -32601, "message": "method not found"})
