"""Read-only extraction and held-out oracle checks for project_dense_real."""
import struct
import tempfile
import unittest
from pathlib import Path

import numpy as np

from project_dense_real import split, vectors


def frame(key, v=None):
    raw = b"" if v is None else np.asarray(v, dtype="<f4").tobytes()
    meta = b'{"text":"private"}'
    body = (struct.pack("<BI", 2 if v is None else 1, len(key)) + key
            + struct.pack("<I", len(raw)) + raw + struct.pack("<I", len(meta))
            + meta + struct.pack("<QI", 0, len(meta)))
    return struct.pack("<I", len(body)) + body


class TestRealVectors(unittest.TestCase):
    def test_extract(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp) / "wal"
            data = (frame(b"a", [1, 0]) + frame(b"b", [2, 0]) + frame(b"a")
                    + frame(b"c", [3, 0]) + frame(b"b", [4, 0]) + frame(b"a", [5, 0]))
            p.write_bytes(data)
            x, count = vectors(p, 2)
            self.assertEqual(count, 5)
            np.testing.assert_array_equal(x, [[3, 0], [4, 0], [5, 0]])
            self.assertEqual(p.read_bytes(), data)
            for bad in (data[:-1], frame(b"a", [1]), frame(b"a", [1, np.nan]),
                        frame(b"_levara_archive_part_v1_x", [1, 0])):
                p.write_bytes(bad)
                with self.assertRaises(ValueError):
                    vectors(p, 2)
                self.assertEqual(p.read_bytes(), bad)

    def test_stable_writes(self):
        x = np.random.default_rng(42).normal(size=(1200, 32)).astype("f")
        base, probes, truth, writes = split(x)
        self.assertEqual((len(probes), len(writes)), (129, 128))
        self.assertEqual(len(np.unique(np.vstack([base, probes, writes]), axis=0)), len(x))
        rows = np.vstack([base, writes]).astype(float)
        scores = probes @ (rows / np.linalg.norm(rows, axis=1)[:, None]).T
        for expected, nearest in zip(truth, np.argsort(-scores)[:, :5]):
            self.assertEqual(expected, set(map(str, nearest)))
