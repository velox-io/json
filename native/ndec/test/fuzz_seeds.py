#!/usr/bin/env python3
"""Write libFuzzer seeds from the repository's own test data.

    fuzz_seeds.py REPO_ROOT MAX_LEN OUT_DIR

Sources: tests/JSONTestSuite, tests/testdata, the small benchmark corpus files,
and every JSON-looking string literal in native/ndec/test/*_tests.c. Each
document that fits is written with several 4-byte trailers, the configuration
fuzz_bind.c and fuzz_window.c read; a longer one is cut to fit.
"""
import ast
import gzip
import hashlib
import pathlib
import re
import sys

LITERAL = re.compile(r'"(?:[^"\\\n]|\\.)*"(?:\s*"(?:[^"\\\n]|\\.)*")*')


def literals(path):
    for m in LITERAL.finditer(path.read_text()):
        body = "".join(re.findall(r'"((?:[^"\\\n]|\\.)*)"', m[0]))
        body = "".join(c if c.isascii() else "".join(f"\\x{b:02x}" for b in c.encode()) for c in body)
        doc = ast.literal_eval(f'b"{body}"')
        if doc[:1] in (b"{", b"[", b'"') and len(doc) > 1:
            yield doc


def documents(root):
    for p in sorted((root / "tests/JSONTestSuite").glob("[iny]_*.json")):
        yield p.read_bytes()
    for p in sorted((root / "tests/testdata").glob("*.json")):
        yield p.read_bytes()
    for p in sorted((root / "benchmark/corpus/testdata").glob("*.gz")):
        with gzip.open(p) as f:
            yield f.read(1 << 16)
    for p in sorted((root / "native/ndec/test").glob("*_tests.c")):
        yield from literals(p)


def main():
    root, limit, out = pathlib.Path(sys.argv[1]), int(sys.argv[2]) - 4, pathlib.Path(sys.argv[3])
    out.mkdir(parents=True, exist_ok=True)
    docs = {d[:limit] for d in documents(root)}
    if len(docs) < 400:
        sys.exit(f"only {len(docs)} seed documents under {root}")
    for d in docs:
        h = hashlib.sha256(d).digest()
        for k in range(4):
            # root type, options, batch sizes, piece size
            cfg = bytes([h[k] & 0xF, h[k + 4] & 0x1F, h[k + 8], (0, 6, 63, 255)[k]])
            (out / f"{h.hex()[:16]}-{k}").write_bytes(d + cfg)
    print(f"{len(docs)} documents, {4 * len(docs)} seeds in {out}")


if __name__ == "__main__":
    main()
