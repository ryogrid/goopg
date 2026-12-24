#!/usr/bin/env python3
"""Tests of toast-mixed-values.py on files made here."""
import os
import struct
import subprocess
import sys
import tempfile
import unittest

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "toast-mixed-values.py")


def page(rows):
    """One heap page with rows of (xmin, infomask, data)."""
    buf, items, end = bytearray(8192), [], 8192
    for xmin, mask, data in rows:
        tup = struct.pack("<IIIHHHHHBx", xmin, 0, 0, 0, 0, 0, 1, mask, 24) + data
        end = (end - len(tup)) & ~7
        buf[end:end + len(tup)] = tup
        items.append(end | 1 << 15 | len(tup) << 17)
    struct.pack_into("<HH", buf, 12, 24 + 4 * len(items), end)
    for i, item in enumerate(items):
        struct.pack_into("<I", buf, 24 + 4 * i, item)
    return bytes(buf)


def chunk(ident, seq, data):
    return struct.pack("<IiI", ident, seq, len(data) + 4 << 2) + data


def row(key, ident, length, chunks):
    return struct.pack("<i", key) + b"\x01" + struct.pack(">III", ident, length, chunks)


class ToastMixedValues(unittest.TestCase):
    def run_on(self, main, toast, out=None):
        with tempfile.TemporaryDirectory() as tmp:
            data = f"{tmp}/data"
            os.makedirs(f"{data}/base/5")
            for name, content in {"PG_VERSION": b"18\n", "base/5/16384": page(main), "base/5/100016384": page(toast)}.items():
                with open(f"{data}/{name}", "wb") as f:
                    f.write(content)
            got = subprocess.run([sys.executable, SCRIPT, data, "--out", out or f"{tmp}/out"], capture_output=True, text=True)
            files = {}
            if os.path.isdir(f"{tmp}/out"):
                for name in os.listdir(f"{tmp}/out"):
                    with open(f"{tmp}/out/{name}", "rb") as f:
                        files[name] = f.read()
            self.assertEqual(sorted(os.listdir(data)), ["PG_VERSION", "base"])
            return got, files

    def test_second_value_is_found(self):
        got, files = self.run_on(
            [(10, 0x100, row(1, 1, 6, 2)), (20, 0x100, row(2, 1, 6, 2)), (20, 0x100, row(3, 2, 3, 1))],
            [(10, 0x100, chunk(1, 0, b"aaa")), (10, 0x100, chunk(1, 1, b"bbb")),
             (20, 0x100, chunk(1, 0, b"ccc")), (20, 0x100, chunk(1, 1, b"ddd")), (20, 0x100, chunk(2, 0, b"eee"))])
        self.assertEqual(files, {"5.16384.0.2.1": b"cccddd"}, got.stdout + got.stderr)
        self.assertEqual(got.returncode, 1)

    def test_rolled_back_value_does_no_harm(self):
        got, files = self.run_on([(20, 0x100, row(2, 1, 3, 1))],
                                 [(10, 0x200, chunk(1, 0, b"aaa")), (20, 0x100, chunk(1, 0, b"ccc"))])
        self.assertEqual((files, got.returncode), ({}, 0), got.stdout + got.stderr)

    def test_unknown_owner_gives_both(self):
        _, files = self.run_on([(30, 0x100, row(1, 1, 3, 1))],
                               [(10, 0x100, chunk(1, 0, b"aaa")), (20, 0x100, chunk(1, 0, b"ccc"))])
        self.assertEqual(files, {"5.16384.0.1.1.xid10": b"aaa", "5.16384.0.1.1.xid20": b"ccc"})

    def test_out_in_the_data_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            with open(f"{tmp}/PG_VERSION", "w"):
                pass
            got = subprocess.run([sys.executable, SCRIPT, tmp, "--out", f"{tmp}/out"], capture_output=True, text=True)
            self.assertIn("must not be in the data directory", got.stderr)
            self.assertEqual(os.listdir(tmp), ["PG_VERSION"])


if __name__ == "__main__":
    unittest.main()
