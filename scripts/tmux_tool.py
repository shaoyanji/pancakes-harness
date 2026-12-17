"""Typed Go Task adapter for a dedicated tmux server per workspace."""

from decimal import Decimal
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time


MAX_BYTES = 1024
SOCKET = "pancakes-" + hashlib.sha256(os.fsencode(Path.cwd())).hexdigest()[:20]
TMUX = ["tmux", "-u", "-L", SOCKET, "-f", "scripts/pancakes.tmux.conf"]
IDS = "#{session_id} #{window_id} #{pane_id}"
STATUS = ("#{?pane_dead,#{?pane_dead_signal,signal=#{pane_dead_signal},"
          "#{?#{==:#{pane_dead_status},},status pending,exited=#{pane_dead_status}}},running}")
ROW = (IDS + " #{session_name}/#{window_name} #{pane_width}x#{pane_height} "
       "#{?window_active,#{?pane_active,active ,},}" + STATUS)
JOBS = {"test": "test", "vet": "vet", "check": "check", "build": "build", "demo": "tmux:demo"}
JOB_PANE = ("#{m/r:^task --taskfile Taskfile[.]tmux[.]yml ("
            + "|".join(JOBS.values()) + ")$,#{pane_start_command}}")


def tmux(*args):
    proc = subprocess.run(TMUX + list(args), stdin=subprocess.DEVNULL,
                          capture_output=True, timeout=3)
    if proc.returncode:
        if args[0] == "list-panes" and (b"no server running" in proc.stderr
                                       or b"No such file or directory" in proc.stderr):
            return ""
        raise ValueError("tmux operation failed; check the target ID and job state")
    return proc.stdout.decode("utf-8", errors="replace").removesuffix("\n")


def integer(value, minimum, maximum):
    if type(value) not in (int, Decimal) or not minimum <= value <= maximum or value != int(value):
        raise ValueError("invalid integer argument")
    return int(value)


def validate(args, required, optional=()):
    if not set(required) <= args.keys() or args.keys() - set(required) - set(optional):
        raise ValueError("missing or unexpected argument")
    for key, value in args.items():
        if key in ("offset", "lines", "wait_seconds", "cells", "enter"):
            continue
        if not isinstance(value, str):
            raise ValueError("expected a string")
        if key == "name" and not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_-]{0,31}", value):
            raise ValueError("invalid name")
        if key == "job" and value not in JOBS:
            raise ValueError("unknown workspace job")
        if key in ("target", "pane", "session"):
            prefixes = {"target": "$@%", "pane": "%", "session": "$"}
            if not re.fullmatch(r"[$@%][0-9]+", value) or value[0] not in prefixes[key]:
                raise ValueError("invalid tmux ID")


def list_panes(args):
    validate(args, (), ("offset",))
    offset = integer(args.get("offset", 0), 0, sys.maxsize)
    rows = tmux("list-panes", "-a", "-F", ROW).splitlines()
    if offset >= len(rows):
        return "No more panes." if offset else "No workspace panes.", {}
    page = []
    for index in range(offset, len(rows)):
        marker = f"[more panes; offset={index}]"
        if len("\n".join(page + [rows[index], marker]).encode()) > MAX_BYTES:
            return "\n".join(page + [marker]), {"next_offset": index}
        page.append(rows[index])
    return "\n".join(page), {}


def pane_status(pane):
    state = tmux("display-message", "-p", "-t", pane, "#{pane_id} " + STATUS)
    if not state.startswith(pane + " "):
        raise ValueError("unknown pane")
    return state


def capture(args):
    validate(args, ("pane",), ("lines", "wait_seconds"))
    pane = args["pane"]
    lines = integer(args.get("lines", 20), 1, 100)
    deadline = time.monotonic() + integer(args.get("wait_seconds", 0), 0, 5)
    pending_polls = 0
    while True:
        state = pane_status(pane)
        if not state.endswith((" running", " status pending")) or time.monotonic() >= deadline:
            break
        if state.endswith(" status pending"):
            pending_polls += 1
            if pending_polls == 2:
                # tmux can miss a child exit and leave its status pending.
                # One no-op child wakes the server's SIGCHLD handler so it
                # reaps outstanding jobs and fires their pane-died hooks.
                tmux("run-shell", "-b", "true")
        time.sleep(0.1)
    # Scrollback is capped in the server config. Join wrapped rows before
    # selecting logical lines, including long lines in narrow panes.
    output = tmux("capture-pane", "-p", "-J", "-t", pane, "-S", "-")
    output = output.rstrip("\n")
    # tmux 3.2 places a fixed exit notice on the last screen row. Without
    # removing it, the blank rows before it can push short jobs out of the tail.
    if not state.endswith(" running"):
        output = re.sub(r"\nPane is dead \((?:status|signal) .*\) *$", "", output).rstrip("\n")
    rows = output.split("\n")[-lines:]
    tail = "\n".join(rows).encode()
    prefix = state + "\n"
    omitted = len(prefix.encode()) + len(tail) > MAX_BYTES
    if omitted:
        # Older tmux versions pad short rows with indistinguishable spaces.
        # Preserve exact rows when they fit, then prefer content over padding.
        compact = "\n".join(row.rstrip(" ") for row in rows).encode()
        marker = "[trailing spaces omitted]\n"
        if len(compact) + len(marker) < len(tail):
            prefix += marker
            tail = compact
    if len(prefix.encode()) + len(tail) > MAX_BYTES:
        prefix += "[earlier output omitted]\n"
        tail = tail[-(MAX_BYTES - len(prefix.encode())):]
    return prefix + tail.decode("utf-8", errors="ignore"), {"omitted": omitted}


def start(tool, args):
    if tool == "tmux_new_session":
        validate(args, ("name", "job"))
        command = ["new-session", "-s", args["name"], "-n", args["job"]]
    elif tool == "tmux_new_window":
        validate(args, ("session", "job"))
        command = ["new-window", "-t", args["session"] + ":", "-n", args["job"]]
    else:
        validate(args, ("pane", "job", "direction"))
        if args["direction"] not in ("right", "down"):
            raise ValueError("expected right or down")
        axis = "-h" if args["direction"] == "right" else "-v"
        command = ["split-window", "-t", args["pane"], axis]
    job = JOBS[args["job"]]
    # Multiple argv entries make tmux exec the fixed program directly.
    return tmux(*command, "-d", "-P", "-F", IDS, "-c", str(Path.cwd()),
                "task", "--taskfile", "Taskfile.tmux.yml", job)


def job_action(pane, command):
    # Check the original argv in the server immediately before the action.
    # An attached operator can add unrelated panes or enable broadcast input.
    condition = JOB_PANE
    if command.startswith("send-keys"):
        condition = ("#{&&:" + JOB_PANE
                     + ",#{&&:#{==:#{pane_dead},0},#{==:#{synchronize-panes},0}}}")
    if tmux("if-shell", "-F", "-t", pane, condition, command, "display-message -p blocked"):
        raise ValueError("expected an eligible workspace job with broadcast input disabled")


def control(tool, args):
    if tool == "tmux_close":
        validate(args, ("target",))
        target = args["target"]
        kind = {"%": "pane", "@": "window", "$": "session"}[target[0]]
        tmux("kill-" + kind, "-t", target)
        return "Closed " + target
    if tool == "tmux_rename":
        validate(args, ("target", "name"))
        target = args["target"]
        if target.startswith("%"):
            raise ValueError("expected a session or window")
        cmd = "rename-window" if target.startswith("@") else "rename-session"
        tmux(cmd, "-t", target, args["name"])
        return "Renamed " + target

    pane = args.get("pane")
    if tool == "tmux_send":
        validate(args, ("pane", "text"), ("enter",))
        text = args["text"]
        enter = args.get("enter", False)
        if not 1 <= len(text) <= 256 or re.search(r"[\x00-\x1f\x7f]", text) or type(enter) is not bool:
            raise ValueError("expected text without ASCII controls and optional boolean enter")
        # Literal UTF-8 bytes cannot be parsed as tmux keys or command separators.
        keys = [f"{byte:02x}" for byte in text.encode()]
        if enter:
            keys.append("0d")
        job_action(pane, f"send-keys -t {pane} -H " + " ".join(keys))
    elif tool == "tmux_resize":
        validate(args, ("pane", "direction", "cells"))
        flag = {"left": "-L", "right": "-R", "up": "-U", "down": "-D"}.get(args["direction"])
        if not flag:
            raise ValueError("invalid direction")
        tmux("resize-pane", "-t", pane, flag, str(integer(args["cells"], 1, 50)))
    else:
        validate(args, ("pane",))
        if tool == "tmux_select":
            tmux("select-window", "-t", pane, ";", "select-pane", "-t", pane)
        elif tool == "tmux_rerun":
            job_action(pane, f"respawn-pane -t {pane}")
        elif tool == "tmux_interrupt":
            job_action(pane, f"send-keys -t {pane} C-c")
        else:
            raise ValueError("unknown operation")
    return tool + " " + pane + " OK"


def main():
    os.environ.pop("TMUX", None)
    os.environ.pop("TMUX_PANE", None)
    tool = sys.argv[1]
    if tool == "attach":
        os.execvp("tmux", TMUX + ["attach-session"])
    request = json.load(sys.stdin, parse_float=Decimal)
    try:
        args = request["args"]
        if request["tool"] != tool or not isinstance(args, dict):
            raise ValueError("invalid tmux request")
        result = {}
        if tool == "tmux_list":
            summary, result = list_panes(args)
        elif tool == "tmux_capture":
            summary, result = capture(args)
        elif tool in ("tmux_new_session", "tmux_new_window", "tmux_split"):
            summary = start(tool, args)
        else:
            summary = control(tool, args)
        response = dict(ok=True, result=result, summary=summary, artifacts=[])
    except (OSError, ValueError, subprocess.TimeoutExpired) as err:
        message = str(err) if isinstance(err, ValueError) else "tmux unavailable or timed out"
        response = dict(ok=False, error={"type": "tool", "message": message})
    response["call_id"] = request["call_id"]
    print(json.dumps(response))


if __name__ == "__main__":
    main()
