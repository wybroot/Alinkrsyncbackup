import hashlib
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from deploy.check_database import check_result, drill, verify


class DatabaseVerifier(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.folder = Path(directory.name)
        self.exported = "2026-01-01T00:00:00.123456789Z"

    def build(self, engine="postgresql", **overrides):
        if engine == "postgresql":
            name, fmt, tool = "database.dump", "PostgreSQL custom", "pg_dump 18"
        else:
            name, fmt, tool = "database.sql", "MySQL SQL, InnoDB single transaction, GTID_PURGED=OFF", "mysqldump 8.4"
        metadata = {"Format": fmt, "Started": self.exported, "Ended": self.exported,
                    "Inspection": {"Tool": tool, "Catalog": {"database": "orders"}}}
        metadata.update(overrides)
        batch = {"Database": engine, "Tool": tool, "Exported": self.exported, "ID": "a" * 32, "Files": []}
        for filename, data in [(name, b"sample"), ("database.json", json.dumps(metadata).encode())]:
            (self.folder / filename).write_bytes(data)
            batch["Files"].append({"Name": filename, "Bytes": len(data), "SHA256": hashlib.sha256(data).hexdigest()})
        (self.folder / "ready.json").write_text(json.dumps(batch))
        return self.folder / name

    def test_online_exports(self):
        for engine in ("mysql", "postgresql"):
            with self.subTest(engine=engine):
                dump = self.build(engine)
                self.assertEqual(verify(self.folder), (engine, "orders", dump))
                dump.unlink()

    def test_unlisted_members(self):
        self.build()
        extra = self.folder / ".partial"
        extra.touch()
        with self.assertRaisesRegex(ValueError, "members"):
            verify(self.folder)
        extra.unlink()
        extra.mkdir()
        with self.assertRaisesRegex(ValueError, "members"):
            verify(self.folder)

    def test_digest_and_type(self):
        dump = self.build()
        dump.write_bytes(b"Sample")
        with self.assertRaisesRegex(ValueError, "digest"):
            verify(self.folder)
        dump.unlink()
        dump.symlink_to("database.json")
        with self.assertRaises(ValueError):
            verify(self.folder)

    def test_inconsistent_metadata_with_matching_digests(self):
        for change in [{"Started": "2025-01-01T00:00:00Z"}, {"Format": "SQL"},
                       {"Inspection": {"Tool": "another", "Catalog": {"database": "orders"}}}]:
            with self.subTest(change=change):
                self.build(**change)
                with self.assertRaisesRegex(ValueError, "metadata"):
                    verify(self.folder)

    def test_empty_rows_are_significant(self):
        for result in (b"", b"\n", b"one\n", b"one\n\n", b"1\t\n2\tvalue\n"):
            check_result(result, result)
            for actual, expected in ((result, result + b"\n"), (result + b"\n", result)):
                with self.subTest(actual=actual, expected=expected), self.assertRaises(ValueError):
                    check_result(actual, expected)
        check_result(b"one\n", b"one")
        with self.assertRaises(ValueError):
            check_result(b"one\n\n", b"one")

    def test_tabular_query_failure_removes_container(self):
        dump = self.build()
        self.image = "postgres:16-alpine"
        self.query = self.folder / "check.sql"
        self.expected = self.folder / "expected.txt"
        self.query.write_bytes(b"SELECT 1, 2;")
        self.expected.write_bytes(b"1\t2\n")
        cid = "a" * 64
        with patch("deploy.check_database.subprocess") as proc:
            proc.check_output.side_effect = [cid, b"1\t2\n\n"]
            proc.run.side_effect = [SimpleNamespace(stdout=b"postgres"),
                                    SimpleNamespace(returncode=0, stdout=b"1"), None, None]
            with self.assertRaisesRegex(ValueError, "baseline"):
                drill("postgresql", "orders", dump, self)
            query = proc.check_output.call_args.args[0]
            self.assertEqual(query[query.index("-F") + 1], "\t")
            proc.run.assert_called_with(["docker", "rm", "-f", "-v", cid], check=True, timeout=60)


if __name__ == "__main__":
    unittest.main()
