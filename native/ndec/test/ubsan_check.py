#!/usr/bin/env python3
"""Compare UBSan reports with the triaged sites.

    ubsan_check.py KNOWN_FILE LOG

Run from native/ndec, where the reported paths are relative to. Exits 1 when a
report has no entry in KNOWN_FILE. Entries that did not fire are listed, since
some fire on one architecture only.
"""
import collections
import pathlib
import re
import sys

REPORT = re.compile(r"^(\S+?):(\d+):\d+: runtime error: (.*)$", re.M)


def main():
    known = {}
    for line in pathlib.Path(sys.argv[1]).read_text().splitlines():
        if line and line[0] not in "# ":
            path, message, source = (part.strip() for part in line.split(" | ", 2))
            known[path, message, source] = 0
    log = pathlib.Path(sys.argv[2]).read_text(errors="replace")
    fresh = collections.Counter()
    for path, line, message in REPORT.findall(log):
        source = pathlib.Path(path).read_text().splitlines()[int(line) - 1].strip()
        for key in known:
            if key[0] == path and message.startswith(key[1]) and key[2] == source:
                known[key] += 1
                break
        else:
            fresh[f"{path}:{line}: {message}\n    {source}"] += 1
    for (path, message, source), n in known.items():
        print(f"{'known ' + str(n) if n else 'silent':>10}  {path} | {message} | {source}")
    for site, n in fresh.items():
        print(f"NEW {n}  {site}")
    sys.exit(1 if fresh else 0)


if __name__ == "__main__":
    main()
