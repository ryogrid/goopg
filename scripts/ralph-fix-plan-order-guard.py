#!/usr/bin/env python3
"""ralph-fix-plan-order-guard.py -- keep .ralph/fix_plan.md task families in order.

Owner decision 2026-12-09: within one `## Mxxxx` milestone section, each
contiguous run of top-level task blocks that share one milestone family
(`M0149`, `M0148`, ...) is kept in ascending natural task-id order.  A new
task is inserted at its sorted position inside its run, never appended after
a larger id and never inserted above a smaller one.  Nested child bullets
stay attached to their parent block and move with it.

Exceptions:
- M0149's non-prefix children: a child whose `Parent:` id is not a prefix of
  its own id (e.g. `M0149-0104` under `M0149-0006`) is placed immediately
  after that parent, before the next natural-id sibling.  This applies to
  the M0149 section only; every other family is pure natural-id order.
- `QUEUE-ORDER-FAMILIES:` is a general owner-only escape hatch; no family is
  currently listed.  If a family is listed there, its section is not sorted
  or checked.
- The banner's explicit "next task" statements still override file order.

Usage:
    scripts/ralph-fix-plan-order-guard.py [--check | --sort] [FILE]

    --check   report every out-of-order task block and exit 1 (default)
    --sort    rewrite FILE in place, atomically

Only sections whose heading starts with `## M` followed by four digits are
checked.  The banner, `## M-NIGHTLY`, `## Archived ...` and prose sections
are left untouched.  Escaped ids (`M0146\\-0010a`) are normalised before
comparison; multi-line task titles are fine because only the id token on the
header line is read.
"""

from __future__ import annotations

import argparse
import os
import re
import sys
import tempfile

# A top-level task header.  The id token ends at whitespace or the closing
# `**`; the title may continue on later lines, so do not require `**` here.
TASK_HEADER = re.compile(r"^(\s*)- \[([ xX!\-])\] \*\*(M\d{4}[^\s*]*)")
PARENT_RE = re.compile(r"^\s*Parent:\s*(\S+)")
SECTION_HEADER = re.compile(r"^## (M\d{4})\b")
BANNER_HEADING = "## Current Priority"
QUEUE_ORDER_TOKEN = "QUEUE-ORDER-FAMILIES:"


def natural_key(task_id: str) -> list[object]:
    """Natural sort key for a task id; backslash escapes are ignored."""
    cleaned = task_id.replace("\\", "")
    return [int(part) if part.isdigit() else part for part in re.split(r"(\d+)", cleaned)]


def task_id_of(line: str) -> str | None:
    m = TASK_HEADER.match(line)
    if not m:
        return None
    # Only top-level task headers are ordered here; nested bullets belong to
    # their parent block and must not be pulled out.
    if m.group(1):
        return None
    return m.group(3).replace("\\", "")


def parent_of(body: list[str], start: int, end: int) -> str | None:
    """Return the clean `Parent:` id of a top-level block, or None."""
    for line in body[start + 1:end]:
        m = PARENT_RE.match(line)
        if not m:
            continue
        parent = m.group(1).replace("\\", "")
        if parent.startswith("M") and "-" in parent:
            return parent
        return None
    return None


def is_m0149_section(heading: str | None) -> bool:
    return bool(heading and heading.startswith("## M0149"))


def split_sections(lines: list[str]) -> list[tuple[str | None, list[str]]]:
    """Split into (heading, body) chunks; the first chunk may have no heading."""
    chunks: list[tuple[str | None, list[str]]] = []
    heading: str | None = None
    body: list[str] = []
    for line in lines:
        if line.startswith("## "):
            if heading is not None or body:
                chunks.append((heading, body))
            heading = line
            body = []
        else:
            body.append(line)
    chunks.append((heading, body))
    return chunks


def banner_lines(lines: list[str]) -> list[str]:
    """Lines of the owner-only `## Current Priority` banner."""
    out: list[str] = []
    inside = False
    for line in lines:
        if not inside:
            if line.rstrip() == BANNER_HEADING:
                inside = True
            continue
        if line.startswith("## "):
            break
        out.append(line)
    return out


def queue_order_families(lines: list[str]) -> set[str]:
    """Families whose file order is a binding canonical queue (not id-sorted)."""
    out: set[str] = set()
    for line in banner_lines(lines):
        i = line.find(QUEUE_ORDER_TOKEN)
        if i < 0:
            continue
        for token in line[i + len(QUEUE_ORDER_TOKEN):].split():
            token = token.strip("`*,;.").replace("\\", "")
            if token:
                out.add(token)
    return out


def is_milestone_section(heading: str | None, skip: set[str]) -> bool:
    if not heading:
        return False
    m = SECTION_HEADER.match(heading)
    return bool(m and m.group(1) not in skip)


def block_runs(body: list[str]) -> list[tuple[int, int, str, list[tuple[int, int, str]]]]:
    """Return (run_start, run_end, prefix, blocks) for each contiguous run.

    A block is (start, end, task_id).  A run is a maximal sequence of adjacent
    task blocks whose ids share the same `Mxxxx` prefix.  Prose between two
    task headers is part of the preceding block.
    """
    starts: list[tuple[int, str]] = []
    for i, line in enumerate(body):
        tid = task_id_of(line)
        if tid is not None:
            starts.append((i, tid))

    if not starts:
        return []

    runs: list[tuple[int, int, str, list[tuple[int, int, str]]]] = []
    run_prefix: str | None = None
    run_blocks: list[tuple[int, int, str]] = []
    run_start = 0

    def flush(run_end: int) -> None:
        nonlocal run_prefix, run_blocks, run_start
        if run_prefix is not None:
            runs.append((run_start, run_end, run_prefix, run_blocks))
        run_prefix = None
        run_blocks = []

    for idx, (start, tid) in enumerate(starts):
        end = starts[idx + 1][0] if idx + 1 < len(starts) else len(body)
        prefix = tid.split("-", 1)[0]
        if run_prefix is None:
            run_prefix = prefix
            run_blocks = [(start, end, tid)]
            run_start = start
        elif prefix == run_prefix:
            run_blocks.append((start, end, tid))
        else:
            flush(start)
            run_prefix = prefix
            run_blocks = [(start, end, tid)]
            run_start = start
    flush(len(body))
    return runs


def expected_blocks(
    body: list[str],
    blocks: list[tuple[int, int, str]],
    nonprefix_after_parent: bool,
) -> list[tuple[int, int, str]]:
    """Natural-id order, with M0149's non-prefix children moved after their parent.

    A child whose `Parent:` id is not a prefix of its own id (e.g. M0149-0104
    under M0149-0006) is emitted immediately after that parent, before the
    next natural-id sibling.  This is the only exception to ascending id
    order; it applies to the M0149 section only.
    """
    ordered = sorted(blocks, key=lambda b: natural_key(b[2]))
    if not nonprefix_after_parent:
        return ordered

    by_id = {b[2]: b for b in ordered}
    parents = {b[2]: parent_of(body, b[0], b[1]) for b in ordered}
    children: dict[str, list[tuple[int, int, str]]] = {}
    nonprefix: set[str] = set()
    for block in ordered:
        tid = block[2]
        parent = parents.get(tid)
        if parent and parent in by_id and not tid.startswith(parent):
            children.setdefault(parent, []).append(block)
            nonprefix.add(tid)

    out: list[tuple[int, int, str]] = []
    emitted: set[str] = set()

    def emit(block: tuple[int, int, str]) -> None:
        tid = block[2]
        if tid in emitted:
            return
        emitted.add(tid)
        out.append(block)
        for child in children.get(tid, []):
            emit(child)

    for block in ordered:
        if block[2] not in nonprefix:
            emit(block)
    for block in ordered:
        if block[2] not in emitted:
            emit(block)
    return out


def check_section(
    heading: str,
    body: list[str],
    line_offset: int,
    nonprefix_after_parent: bool = False,
) -> list[str]:
    problems: list[str] = []
    for _run_start, _run_end, _prefix, blocks in block_runs(body):
        expected = expected_blocks(body, blocks, nonprefix_after_parent)
        if len(expected) != len(blocks):
            problems.append(f"{heading}: internal block count mismatch")
            continue
        for actual, want in zip(blocks, expected):
            if actual[2] != want[2]:
                problems.append(
                    f"{heading}: line {line_offset + actual[0] + 2}: {actual[2]} "
                    f"is out of order; expected {want[2]} "
                    f"(line {line_offset + want[0] + 2})"
                )
                break
    return problems


def check(lines: list[str]) -> list[str]:
    skip = queue_order_families(lines)
    problems: list[str] = []
    offset = 0
    for heading, body in split_sections(lines):
        if is_milestone_section(heading, skip):
            problems.extend(
                check_section(
                    heading or "",
                    body,
                    offset,
                    is_m0149_section(heading),
                )
            )
        offset += len(body) + (1 if heading is not None else 0)
    return problems


def sort_section(body: list[str], nonprefix_after_parent: bool = False) -> tuple[list[str], int]:
    runs = block_runs(body)
    if not runs:
        return body, 0
    out: list[str] = []
    cursor = 0
    moved = 0
    for run_start, run_end, _prefix, blocks in runs:
        out.extend(body[cursor:run_start])
        ordered = expected_blocks(body, blocks, nonprefix_after_parent)
        moved += sum(1 for a, b in zip(blocks, ordered) if a[2] != b[2])
        for start, end, _tid in ordered:
            out.extend(body[start:end])
        cursor = run_end
    out.extend(body[cursor:])
    return out, moved


def sort_lines(lines: list[str]) -> tuple[list[str], int, int]:
    skip = queue_order_families(lines)
    out: list[str] = []
    moved = 0
    sections = 0
    for heading, body in split_sections(lines):
        if heading is not None:
            # Keep a blank line before a section heading; sorting moves the
            # blank line that used to precede it with the last task block.
            if out and out[-1].strip() != "":
                out.append("")
            out.append(heading)
        if is_milestone_section(heading, skip):
            body, n = sort_section(body, is_m0149_section(heading))
            moved += n
            sections += 1
        out.extend(body)
    return out, moved, sections


def atomic_write(path: str, lines: list[str]) -> None:
    directory = os.path.dirname(os.path.abspath(path)) or "."
    fd, tmp = tempfile.mkstemp(prefix=".fix-plan-order-", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as fh:
            fh.write("\n".join(lines))
            if lines and not lines[-1].endswith("\n"):
                fh.write("\n")
        os.chmod(tmp, os.stat(path).st_mode & 0o777)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("file", nargs="?", default=".ralph/fix_plan.md")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true", help="report out-of-order tasks (default)")
    mode.add_argument("--sort", action="store_true", help="rewrite the file in sorted order")
    args = parser.parse_args()

    with open(args.file, encoding="utf-8") as fh:
        lines = fh.read().splitlines()

    if args.sort:
        ordered, moved, sections = sort_lines(lines)
        if ordered == lines:
            print(f"fix-plan-order: already sorted ({sections} milestone sections)")
            return 0
        atomic_write(args.file, ordered)
        print(f"fix-plan-order: sorted {sections} milestone sections, {moved} block(s) moved")
        return 0

    problems = check(lines)
    if problems:
        print(f"fix-plan-order: {len(problems)} out-of-order task block(s)")
        for problem in problems:
            print("  " + problem)
        print("Insert each task at its ascending natural-id position (see the banner task-order rule).")
        return 1
    print("fix-plan-order: OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
