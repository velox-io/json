#!/usr/bin/env python3
"""Measure the worst-case native stack of a shipped blob, from its machine code.

    stackaudit.py [--objdump PATH] [-v] BLOB ENTRY=BUDGET [ENTRY=BUDGET ...]

Cross-check for scripts/cmd/stackdepth. That tool pattern-matches prologues;
this one propagates the stack pointer along every path of every function, so
shrink-wrapped prologues, split allocations (pre-index store, then sub) and
the slack of `and $-N, %rsp` all count. An instruction that moves SP in a way
the model does not know is an error, never a zero.

Convention: depth is the bytes below SP as it stands on entry to C. On amd64
that SP already points at the return address the Go caller pushed. The entry
SP is 8-aligned on amd64 (Go promises no more) and 16-aligned on arm64; every
entry alignment is evaluated and the worst one reported.

Transfers:
  direct call       caller depth at the site, plus 8 on amd64, plus callee
  direct jump out   tail call: caller depth at the site plus callee
  indirect jump     computed goto; every block no direct edge reaches is
                    entered at the depth of an indirect jump, and disagreeing
                    depths are an error. At depth 0 it would be an indirect
                    tail call with an unknown target: an error
  indirect call     unknown target: an error
  recursion         unbounded: an error

Budgets: the bytes Go guarantees between the entry SP and stack.lo. With
stackGuard = 928 (800 nosplit + 128 small frame) and strict comparisons:
  no reserve        amd64 800, arm64 816: the caller's frame may end 128 bytes
                    below the guard, and CALL pushes 8 more on amd64
  stackReserve      amd64 1200, arm64 1088: its check covers its own frame
"""
import argparse
import bisect
import functools
import re
import subprocess
import sys

ALIGN = 64  # SP is tracked modulo this; no frame aligns further
SYM = re.compile(r"^([0-9a-f]+) .{7} \.text\s+([0-9a-f]+)\s+(?:\.hidden )?(\S+)$")
INSN = re.compile(r"^\s*([0-9a-f]+):\s+(\S.*)$")


class AuditError(Exception):
    pass


def run(*cmd):
    return subprocess.run(cmd, check=True, capture_output=True, text=True).stdout


class Blob:
    def __init__(self, objdump, path):
        head = run(objdump, "-f", path)
        self.amd64 = "x86-64" in head or "x86_64" in head
        self.funcs = {}  # start -> (name, size); a merged blob repeats static names
        for line in run(objdump, "-t", path).splitlines():
            m = SYM.match(line)
            if m and " F " in line and int(m[2], 16):
                self.funcs[int(m[1], 16)] = (m[3], int(m[2], 16))
        self.insns = {}
        comment = r"\s+(?:#|<)" if self.amd64 else r"\s+(?://|<)"
        for line in run(objdump, "-d", "--no-show-raw-insn", path).splitlines():
            m = INSN.match(line)
            if m:
                text = re.split(comment, m[2])[0]
                self.insns[int(m[1], 16)] = " ".join(text.split())
        self.addrs = sorted(self.insns)

    # step returns (new_depth, kind, target); kind is one of
    # None, 'call', 'jump', 'cond', 'ijump', 'icall', 'stop'.
    def step(self, text, depth, entry_mod):
        op, _, args = text.partition(" ")
        return (self.step_amd64 if self.amd64 else self.step_arm64)(op, args, depth, entry_mod)

    def step_amd64(self, op, args, d, mod):
        if op == "pushq":
            return d + 8, None, None
        if op == "popq":
            return d - 8, None, None
        if op in ("retq", "ud2", "hlt"):
            return d, "stop", None
        if op == "callq":
            return (d, "icall", None) if "*" in args else (d, "call", int(args, 16))
        if op == "jmpq" and "*" in args:
            return d, "ijump", None
        if op in ("jmp", "jmpq"):
            return d, "jump", int(args, 16)
        if op.startswith("j"):
            return d, "cond", int(args, 16)
        if args.endswith(", %rsp"):
            m = re.fullmatch(r"\$(-?0x[0-9a-f]+|-?\d+), %rsp", args)
            if op == "subq" and m:
                return d + int(m[1], 0), None, None
            if op == "addq" and m:
                return d - int(m[1], 0), None, None
            if op == "andq" and m:
                return d + (mod - d) % -int(m[1], 0), None, None
            m = re.fullmatch(r"(-?0x[0-9a-f]+)\(%rbp\), %rsp", args)
            if op == "leaq" and m:
                return ("rbp", int(m[1], 16)), None, None
            if op == "movq" and args == "%rbp, %rsp":
                return ("rbp", 0), None, None
            if not op.startswith(("cmp", "test")):
                raise AuditError(f"unmodelled SP write: {op} {args}")
        if re.search(r"%(rsp|esp|sp|spl)$", args) and not args.endswith("%rsp"):
            raise AuditError(f"unmodelled SP write: {op} {args}")
        return d, None, None

    def step_arm64(self, op, args, d, mod):
        if op in ("ret", "brk", "udf"):
            return d, "stop", None
        if op == "bl":
            return d, "call", int(args, 16)
        if op == "blr":
            return d, "icall", None
        if op == "br":
            return d, "ijump", None
        if op == "b":
            return d, "jump", int(args, 16)
        if op.startswith("b.") or op in ("cbz", "cbnz", "tbz", "tbnz"):
            return d, "cond", int(args.split(", ")[-1], 16)
        m = re.search(r"\[sp, #(-?0x[0-9a-f]+)\]!$", args) or re.search(r"\[sp\], #(-?0x[0-9a-f]+)$", args)
        if m:
            return d - int(m[1], 16), None, None
        if re.search(r"\[sp.*\]!$|\[sp\], ", args):
            raise AuditError(f"unmodelled SP write: {op} {args}")
        if args.startswith("sp, "):
            m = re.fullmatch(r"sp, sp, #(0x[0-9a-f]+)(, lsl #12)?", args)
            if op in ("sub", "add") and m:
                n = int(m[1], 16) << (12 if m[2] else 0)
                return d + n if op == "sub" else d - n, None, None
            m = re.fullmatch(r"sp, x29, #(0x[0-9a-f]+)", args)
            if op == "sub" and m:
                return ("rbp", -int(m[1], 16)), None, None
            if op == "mov" and args == "sp, x29":
                return ("rbp", 0), None, None
            if op not in ("cmp", "cmn", "tst"):
                raise AuditError(f"unmodelled SP write: {op} {args}")
        return d, None, None

    # frame_pointer returns the depth the frame register holds after text, or
    # None when text does not set it.
    def frame_pointer(self, text, d):
        if self.amd64:
            return d if text == "movq %rsp, %rbp" else None
        if text == "mov x29, sp":
            return d
        m = re.fullmatch(r"add x29, sp, #(0x[0-9a-f]+)", text)
        return d - int(m[1], 16) if m else None

    @functools.lru_cache(maxsize=None)
    def walk(self, start, mod):
        """Own peak depth and the outgoing edges of one function."""
        name, size = self.funcs[start]
        end = start + size
        lo = self.index(start)
        body = []
        while lo < len(self.addrs) and self.addrs[lo] < end:
            body.append(self.addrs[lo])
            lo += 1
        following = dict(zip(body, body[1:]))
        depth, edges, peak, goto_depths = {}, set(), 0, set()
        work = [(start, 0, None)]
        while True:
            while work:
                pc, d, fp = work.pop()
                while True:
                    if pc is None or not start <= pc < end:
                        raise AuditError(f"{name}: control falls out of the function at depth {d}")
                    if pc in depth:
                        if depth[pc] != d:
                            raise AuditError(f"{name}+{pc-start:#x}: depths {depth[pc]} and {d} meet")
                        break
                    depth[pc] = d
                    text = self.insns[pc]
                    try:
                        nd, kind, target = self.step(text, d, mod)
                    except AuditError as e:
                        raise AuditError(f"{name}+{pc-start:#x}: {e}") from None
                    if isinstance(nd, tuple):
                        if fp is None:
                            raise AuditError(f"{name}+{pc-start:#x}: SP restored from an unset frame pointer")
                        nd = fp - nd[1]
                    if self.frame_pointer(text, d) is not None:
                        fp = self.frame_pointer(text, d)
                    d = nd
                    peak = max(peak, d)
                    if kind == "icall":
                        raise AuditError(f"{name}+{pc-start:#x}: indirect call")
                    if kind == "ijump":
                        if d == 0:
                            raise AuditError(f"{name}+{pc-start:#x}: indirect tail call")
                        goto_depths.add((d, fp))
                        break
                    if kind == "stop":
                        break
                    if kind == "call":
                        edges.add((target, d + (8 if self.amd64 else 0), False))
                    elif kind in ("jump", "cond"):
                        if start <= target < end and target != start:
                            if kind == "jump":
                                pc = target
                                continue
                            work.append((target, d, fp))
                        else:
                            edges.add((target, d, True))
                            if kind == "jump":
                                break
                    pc = following.get(pc)
            rest = [a for a in body if a not in depth and not self.filler(a)]
            if not rest:
                return peak, frozenset(edges)
            if len(goto_depths) != 1:
                raise AuditError(f"{name}+{rest[0]-start:#x}: {len(rest)} instructions reached by no direct "
                                 f"edge, indirect jump depths {sorted(d for d, _ in goto_depths)}")
            work.append((rest[0], *next(iter(goto_depths))))

    def filler(self, addr):
        return self.insns[addr].split(" ")[0] in ("nop", "nopw", "nopl", "int3", "udf", "ud2", "brk", "data16")

    def index(self, addr):
        i = bisect.bisect_left(self.addrs, addr)
        if i == len(self.addrs) or self.addrs[i] != addr:
            raise AuditError(f"no instruction at {addr:#x}")
        return i

    @functools.lru_cache(maxsize=None)
    def deepest(self, start, mod, active=()):
        """Worst depth below the entry SP of the function at start, and its chain."""
        name = self.funcs[start][0]
        if start in active:
            raise AuditError("recursion through " + name)
        peak, edges = self.walk(start, mod)
        best = (peak, ((name, peak),))
        for target, at, _tail in edges:
            if target not in self.funcs:
                raise AuditError(f"{name}: transfer to {target:#x}, not a function start")
            sub, chain = self.deepest(target, (mod - at) % ALIGN, active + (start,))
            if at + sub > best[0]:
                best = (at + sub, ((name, at),) + chain)
        return best

    def entry(self, name):
        found = [a for a, (n, _) in self.funcs.items() if n == name]
        if len(found) != 1:
            raise AuditError(f"{len(found)} symbols of that name")
        return found[0]


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--objdump", default="llvm-objdump")
    ap.add_argument("-v", action="store_true", help="print the deepest chain of every entry")
    ap.add_argument("blob")
    ap.add_argument("entry", nargs="+")
    a = ap.parse_args()
    blob = Blob(a.objdump, a.blob)
    failed = False
    for spec in a.entry:
        name, _, budget = spec.partition("=")
        try:
            step = 8 if blob.amd64 else 16
            depth, chain = max(blob.deepest(blob.entry(name), m) for m in range(0, ALIGN, step))
        except AuditError as e:
            print(f"ERROR {name}: {e}")
            failed = True
            continue
        over = depth > int(budget)
        failed |= over
        print(f"{'FAIL' if over else 'OK  '} {name}: depth {depth} budget {budget} margin {int(budget)-depth}")
        if a.v or over:
            for i, (fn, at) in enumerate(chain):
                print(f"       {'  '*i}{fn} {at}")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
