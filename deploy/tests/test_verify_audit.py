import hashlib
import json
from pathlib import Path
import tempfile
import unittest
import zipfile

from deploy.verify_audit import verify


class AuditVerifier(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "audit.zip"

    def build(self, *, empty=False, change=None, extra=False):
        name = "events-000001.jsonl"
        content = b'{"action":"read","actor":"ops","at":"123","outcome":"succeeded","target":"test"}\n'
        part = {"File": name, "Rows": 1, "SHA256": hashlib.sha256(content).hexdigest()}
        if change:
            part.update(change)
        manifest = {"Format": "alink-audit-v1", "ID": "a" * 32, "Rows": 0 if empty else 1,
                    "Parts": [] if empty else [part]}
        with zipfile.ZipFile(self.path, "w") as archive:
            if not empty:
                archive.writestr(name, content)
            if extra:
                archive.writestr("extra.json", "{}")
            archive.writestr("manifest.json", json.dumps(manifest))
        return hashlib.sha256(self.path.read_bytes()).hexdigest()

    def test_valid(self):
        self.assertEqual(verify(self.path, self.build().upper())["rows"], 1)
        self.assertEqual(verify(self.path, self.build(empty=True))["rows"], 0)

    def test_wrong_or_missing_digest(self):
        self.build()
        for digest in ("", "a" * 64):
            with self.assertRaises(ValueError):
                verify(self.path, digest)

    def test_invalid_parts(self):
        for change in ({"Rows": 2}, {"File": "../missing"}, {"SHA256": "0" * 64}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                verify(self.path, self.build(change=change))
        with self.assertRaises(ValueError):
            verify(self.path, self.build(extra=True))

    def test_truncated(self):
        digest = self.build()
        self.path.write_bytes(self.path.read_bytes()[:-10])
        with self.assertRaises(ValueError):
            verify(self.path, digest)
