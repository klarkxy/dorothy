"""Verify that history/ only gains files or bytes between two Git trees."""

from __future__ import annotations

import argparse
import subprocess
import sys


def git(*args: str) -> bytes:
    return subprocess.check_output(["git", *args])


def violations(base: str, head: str):
    """Yield violations, treating every existing path as append-only."""
    raw = git(
        "diff", "--raw", "-z", "--no-abbrev", "--no-renames", "--no-ext-diff",
        base, head, "--", "history",
    )
    fields = iter(raw.split(b"\0")[:-1])
    for header, path in zip(fields, fields, strict=True):
        old_mode, new_mode, old_sha, new_sha, status = header[1:].decode("ascii").split()
        name = path.decode("utf-8", "backslashreplace")
        if status == "D":
            yield f"{name!r}: existing path removed or renamed"
        elif status == "A":
            continue
        elif old_mode != new_mode or status != "M":
            yield f"{name!r}: file type, mode, or change status changed"
        elif not git("cat-file", "blob", new_sha).startswith(git("cat-file", "blob", old_sha)):
            yield f"{name!r}: original bytes changed or truncated"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base", help="original commit or tree")
    parser.add_argument("head", help="proposed commit or tree")
    args = parser.parse_args()
    errors = list(violations(args.base, args.head))
    for error in errors:
        print(error, file=sys.stderr)
    return int(bool(errors))


if __name__ == "__main__":
    raise SystemExit(main())
