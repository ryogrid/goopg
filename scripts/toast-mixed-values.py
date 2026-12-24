#!/usr/bin/env python3
"""Find large values that share a chunk_id in a goopg data directory, and extract them.

  toast-mixed-values.py DATADIR            list the damaged rows
  toast-mixed-values.py DATADIR --out DIR  also write the value of each damaged row to DIR

Older servers could give a new large value the chunk_id of an old one (see "Large
values that were mixed up" in docs/reference/upgrade-notes-part-two.md). goopg never
deletes chunks, so the chunks of both values are still in the file; each has the
xmin of the transaction that stored it, as has the row that it belongs to.

Only reads the data directory, which must be of a stopped server or a copy of one.
"""
import argparse
import glob
import os
import struct
import sys

PAGE = 8192
TOAST_OFFSET = 100_000_000  # toastRelOIDOffset
COMPRESSED = 1 << 31  # toastCompressedFlag


def tuples(path):
    """Yields (block, offset, xmin, xmax, infomask, data) for each tuple of a relation."""
    segments = [path]
    while os.path.exists(f"{path}.{len(segments)}"):
        segments.append(f"{path}.{len(segments)}")
    block = 0
    for segment in segments:
        with open(segment, "rb") as f:
            while len(page := f.read(PAGE)) == PAGE:
                lower = struct.unpack_from("<H", page, 12)[0]
                for i in range(max(0, lower - 24) // 4):
                    item = struct.unpack_from("<I", page, 24 + 4 * i)[0]
                    start, flags, length = item & 0x7FFF, item >> 15 & 3, item >> 17
                    if flags != 1 or length < 23 or start + length > PAGE:
                        continue
                    tup = page[start:start + length]
                    xmin, xmax = struct.unpack_from("<II", tup, 0)
                    mask, hoff = struct.unpack_from("<HB", tup, 20)
                    yield block, i + 1, xmin, xmax, mask, tup[hoff:]
                block += 1


def varlena(data, off):
    if data[off] & 1:
        return data[off + 1:off + (data[off] >> 1)]
    off = (off + 3) & ~3
    return data[off + 4:off + (struct.unpack_from("<I", data, off)[0] >> 2)]


def pglz(blob):
    size = struct.unpack_from("<I", blob, 4)[0] & 0x3FFFFFFF
    src, out = 8, bytearray()
    while src < len(blob) and len(out) < size:
        control, src = blob[src], src + 1
        for _ in range(8):
            if src >= len(blob) or len(out) >= size:
                break
            if control & 1:
                length, back = (blob[src] & 15) + 3, (blob[src] & 0xF0) << 4 | blob[src + 1]
                src += 2
                if length == 18:
                    length, src = length + blob[src], src + 1
                for _ in range(length):
                    out.append(out[-back])
            else:
                out.append(blob[src])
                src += 1
            control >>= 1
    if len(out) != size:
        raise ValueError(f"{len(out)} bytes instead of {size}")
    return bytes(out)


def read_as_goopg(order, chunks):
    """The stored bytes that DetoastValue returns: the scan ends when each chunk_seq was seen."""
    got = {}
    for seq, data in order:
        if seq < chunks:
            got[seq] = data
            if len(got) == chunks:
                break
    return b"".join(got[s] for s in sorted(got))


def check(datadir, toast, args):
    db, number = os.path.basename(os.path.dirname(toast)), int(os.path.basename(toast)) - TOAST_OFFSET
    versions, order = {}, {}  # chunk_id -> xmin -> chunk_seq -> data; chunk_id -> [(chunk_seq, data)]
    for _, _, xmin, _, mask, data in tuples(toast):
        if mask & 0x0300 == 0x0200:  # HEAP_XMIN_INVALID: rolled back
            continue
        ident, seq = struct.unpack_from("<Ii", data, 0)
        chunk = varlena(data, 8)
        versions.setdefault(ident, {}).setdefault(xmin, {})[seq] = chunk
        order.setdefault(ident, []).append((seq, chunk))
    shared = {ident for ident, v in versions.items() if len(v) > 1}
    if not shared:
        return 0
    mains = [p for p in [f"{datadir}/base/{db}/{number}", *glob.glob(f"{datadir}/pg_tblspc/*/*/{db}/{number}")] if os.path.exists(p)]
    wrong = 0
    for block, offset, xmin, xmax, mask, data in (t for main in mains for t in tuples(main)):
        if mask & 0x0300 == 0x0200:
            continue
        nth = 0
        for at in range(0, len(data) - 12, 4):
            if data[at] != 1:
                continue
            ident, length, word = struct.unpack_from(">III", data, at + 1)
            chunks = word & ~COMPRESSED
            fits = {x: b"".join(v[s] for s in sorted(v)) for x, v in versions.get(ident, {}).items() if len(v) == chunks}
            fits = {x: v for x, v in fits.items() if len(v) == length}
            if not fits:
                continue
            nth += 1
            if ident not in shared:
                continue
            if xmin in fits:
                fits = {xmin: fits[xmin]}
            seen = read_as_goopg(order[ident], chunks)
            if len(fits) == 1 and seen in fits.values():
                continue
            wrong += 1
            old = "" if mask & 0x0800 else f", deleted or updated by transaction {xmax}"
            sure = "" if len(fits) == 1 else f", one of {len(fits)} values"
            print(f"database {db} relfilenode {number} ctid ({block},{offset}) large value {nth} of the row: chunk_id {ident}{sure}{old}")
            for x, stored in fits.items() if args.out else ():
                name = f"{args.out}/{db}.{number}.{block}.{offset}.{nth}" + ("" if len(fits) == 1 else f".xid{x}")
                try:
                    value = pglz(stored) if word & COMPRESSED else stored
                except (ValueError, IndexError) as err:
                    print(f"  {name}: cannot be decompressed: {err}")
                    continue
                with open(name, "wb") as f:
                    f.write(value)
    return wrong


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("datadir")
    parser.add_argument("--out", help="directory for the values")
    args = parser.parse_args()
    if not os.path.exists(f"{args.datadir}/PG_VERSION"):
        sys.exit(f"{args.datadir} is not a data directory")
    if os.path.exists(f"{args.datadir}/postmaster.pid"):
        sys.exit("postmaster.pid exists: use the directory of a server that was stopped, or a copy of it")
    if args.out:
        if os.path.commonpath([os.path.realpath(args.datadir), os.path.realpath(args.out)]) == os.path.realpath(args.datadir):
            sys.exit("--out must not be in the data directory")
        os.makedirs(args.out, exist_ok=True)
    wrong = 0
    for path in sorted(glob.glob(f"{args.datadir}/base/*/*")):
        name = os.path.basename(path)
        if name.isdigit() and TOAST_OFFSET < int(name) < 2 * TOAST_OFFSET:
            wrong += check(args.datadir, path, args)
    print(f"{wrong} damaged values")
    return 1 if wrong else 0


if __name__ == "__main__":
    sys.exit(main())
