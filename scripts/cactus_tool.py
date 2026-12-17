"""JSON stdin/stdout adapter for the workspace read tasks in Taskfile.yml."""

from decimal import Decimal
import json
from pathlib import Path
import subprocess
import sys


MAX_BYTES = 1024
OMITTED = b"\n[more output omitted]"


def workspace_file(name):
    if not isinstance(name, str) or not name or Path(name).is_absolute():
        raise ValueError("expected a relative file path")
    if any(part.startswith(".") for part in Path(name).parts):
        raise ValueError("expected a non-hidden file path")
    path = Path(name).resolve(strict=True)
    relative = path.relative_to(Path.cwd())
    if any(part.startswith(".") for part in relative.parts) or not path.is_file():
        raise ValueError("expected a regular workspace file")
    return path


def command(argv, args):
    # Only fill individual argv slots. Task owns the command and flags.
    expected = {"path"}
    if "{pattern}" in argv:
        expected.update(("pattern", "additional_paths"))
        pattern = args.get("pattern")
        if not isinstance(pattern, str) or not pattern or "\n" in pattern:
            raise ValueError("expected a nonempty literal pattern")
        argv[argv.index("{pattern}")] = pattern
    elif "{lines}" in argv:
        expected.add("lines")
        lines = args.get("lines", 10)
        if type(lines) not in (int, Decimal) or not 1 <= lines <= 50 or lines != int(lines):
            raise ValueError("expected 1 to 50 lines")
        argv[argv.index("{lines}")] = str(int(lines))
    if args.keys() - expected:
        raise ValueError("unexpected argument")
    return argv


def read_file(argv, path, limit=MAX_BYTES):
    with path.open("rb") as source, subprocess.Popen(
        argv, stdin=source, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL
    ) as proc:
        output = proc.stdout.read(limit + 1)
        if len(output) > limit:
            proc.kill()
            prefix = output[:limit - len(OMITTED)]
            text = prefix.decode("utf-8", errors="ignore") + OMITTED.decode()
            return text, True
        status = proc.wait()
    if status == 1 and argv[0] == "grep":
        return "No matches.", False
    if status != 0:
        raise ValueError("command failed")
    # grep -n prefixes text matches with a line number. Binary matches
    # produce a notice on stderr (GNU) or an unnumbered notice on stdout.
    if argv[0] == "grep" and not output[:1].isdigit():
        return "Binary file matches.", False
    text = output.decode("utf-8")
    if argv[0] == "wc":
        return text.strip(), False
    return text.removesuffix("\n") or "(empty)", False


def read_workspace(argv, args):
    extra = args.get("additional_paths", [])
    if not isinstance(extra, list) or len(extra) > 7:
        raise ValueError("expected up to seven additional files")
    names = [args.get("path"), *extra]
    paths = [workspace_file(name) for name in names]
    if not extra:
        return read_file(argv, paths[0])

    # Validate the whole batch up front and reserve space for every file.
    labels = [json.dumps(name, ensure_ascii=False) + ": " for name in names]
    overhead = sum(len(label.encode()) for label in labels) + len(labels) - 1
    limit = (MAX_BYTES - overhead) // len(paths)
    if limit < len(OMITTED) + 1:
        raise ValueError("file names exceed summary budget")
    sections = []
    omitted = False
    for label, path in zip(labels, paths):
        text, clipped = read_file(argv, path, limit)
        sections.append(label + text)
        omitted |= clipped
    return "\n".join(sections), omitted


def main():
    # JSON Schema integers include 1.0 and 1e0. Keep fractions exact until validation.
    request = json.load(sys.stdin, parse_float=Decimal)
    try:
        args = request["args"]
        if request["tool"] != sys.argv[1] or not isinstance(args, dict):
            raise ValueError("invalid tool request")
        argv = command(sys.argv[1:], args)
        text, omitted = read_workspace(argv, args)
        response = dict(ok=True, result={"omitted": omitted}, summary=text, artifacts=[])
    except (OSError, ValueError, RuntimeError):
        response = dict(ok=False, error={"type": "tool", "message": "Invalid arguments or unreadable workspace file"})
    response["call_id"] = request["call_id"]
    print(json.dumps(response))


if __name__ == "__main__":
    main()
