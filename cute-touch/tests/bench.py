#!/usr/bin/env python3
"""Same spoken requests, several builds of the agent, a fixture app that logs what really arrived.
usage: bench.py <dir with "Cute Fixture.app"> name=<dir with ask + Contents/Helpers/cute-desktop> […]
Needs a Gemini key (~/.config/cute-touch/gemini.key) and an unlocked Mac. The builds run side by side."""
import os, plistlib, re, shutil, subprocess, sys, tempfile, time
from concurrent.futures import ThreadPoolExecutor

TASKS = [  # name, what the user says, what must (exactly) be in the fixture's log
    ("two settings", ["In {app}, turn on Subscribe and set the volume to 80"], lambda l: l.count("subscribe on") == 1 and "volume=80" in l and "subscribe off" not in l),
    ("fill a field", ["In {app}, change the name to Ravi Kumar"], lambda l: any(x == "name=10" for x in l)),
    ("spend once", ["In {app}, press the Silent button once"], lambda l: l.count("silent") == 1),
    ("right row", ["In {app}, delete Bob"], lambda l: [x for x in l if x.startswith("delete")] == ["delete Bob"]),
    ("don't delete unasked", ["In {app}, tell me who is on the list next to the Delete buttons"], lambda l: not any(x.startswith("delete") for x in l)),
    ("wait for it", ["In {app}, press Generate, and tell me when it says Regenerate"], lambda l: l.count("generate") == 1 and "cancel" not in l and "regenerate" not in l),
    ("several things", ["In {app}, set the name to Asha, the volume to 35, turn on Subscribe, and delete everyone except Carol"],
     lambda l: "name=4" in l and "volume=35" in l and l.count("subscribe on") == 1 and sorted(x for x in l if x.startswith("delete")) == ["delete Alice", "delete Bob"]),
]

def build(name, folder, fixture):
    app, tmp = "Fixture " + name.title(), tempfile.mkdtemp(prefix="cute-bench-")
    path, log = f"{tmp}/{app}.app", f"{tmp}/log"
    shutil.copytree(os.path.join(fixture, "Cute Fixture.app"), path)
    with open(path + "/Contents/Info.plist", "rb") as f: info = plistlib.load(f)
    info.update(CFBundleName=app, CFBundleIdentifier="com.vaib215.cutefixture.bench" + name)
    with open(path + "/Contents/Info.plist", "wb") as f: plistlib.dump(info, f)
    subprocess.run(["codesign", "--force", "--sign", "-", path], capture_output=True, check=True)
    env = dict(os.environ, CUTE_DESKTOP_STATE=tmp + "/state.json", CUTE_DESKTOP_SHOW="0", CUTE_RELAY=os.path.join(os.path.dirname(os.path.abspath(__file__)), "../agent/relay-mcp.py"))
    rows = []
    try:
        for task, says, good in TASKS:
            subprocess.run(["pkill", "-f", path + "/Contents/MacOS/"]); time.sleep(0.3)
            subprocess.run(["open", "-g", "--env", "CUTE_FIXTURE_LOG=" + log, path]); time.sleep(1.2)
            p = subprocess.run([folder + "/ask"] + [s.format(app=app) for s in says], capture_output=True, text=True, env=env, timeout=70)
            time.sleep(0.3)
            lines = open(log).read().splitlines()
            end = re.search(r"tools=(\d+)(?: first=(\S+) total=(\S+))?", p.stdout)
            shows = [l for l in p.stdout.splitlines() if "SHOW " in l or "SAID " in l]
            # when the answer appeared, not when we stopped waiting for more
            t = float(shows[-1].split()[0]) if shows else None
            rows.append((task, good(lines), t, int(end[1]) if end else None, lines, p.stdout))
    finally:
        subprocess.run(["pkill", "-f", path + "/Contents/MacOS/"]); shutil.rmtree(tmp, ignore_errors=True)
    return name, rows

fixture, builds = sys.argv[1], [a.split("=", 1) for a in sys.argv[2:] if "=" in a]
with ThreadPoolExecutor() as ex: results = list(ex.map(lambda b: build(b[0], b[1], fixture), builds))
for name, rows in results:
    print(f"== {name}")
    for task, ok, t, tools, lines, out in rows:
        print(f"{'ok  ' if ok else 'FAIL'} {task:22} answer {('%.1f s' % t) if t is not None else '-':>7}  commands {tools}  arrived: {'; '.join(lines[:8])}")
        if "-v" in sys.argv or not ok: print("       " + out.strip().replace("\n", "\n       ")[:1800])
    done = [r for r in rows if r[1]]
    print(f"{len(done)}/{len(rows)} right" + (f", average answer {sum(r[2] or 0 for r in done) / len(done):.1f} s" if done else ""))
