import json
from pathlib import Path
import sqlite3
import tempfile
import unittest

from audit_prime_meals import AuditError
from import_history import HistoryConflict, snapshot_rows


class SnapshotTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name) / "fixture.db"
        db = self.db = sqlite3.connect(self.path)
        self.addCleanup(db.close)
        schema = json.loads(Path(__file__).with_name("history_schema.json").read_text())
        for table, spec in schema.items():
            columns = ", ".join('"' + name + '"' for name in spec["columns"])
            keys = ", ".join('"' + name + '"' for name in spec["key"])
            db.execute(f'CREATE TABLE "{table}" ({columns}, PRIMARY KEY ({keys}))')
        db.execute("INSERT INTO records(id,kind,active) VALUES ('sample','meal',1)")
        db.execute("INSERT INTO meal_records(record_id,food,portion,protein_g) VALUES ('sample','test','half',0.0)")
        db.commit()

    def test_unknown_date_mass_and_fat(self):
        rows = {name: fields for name, _, fields in snapshot_rows(self.path)}
        self.assertIsNone(rows["records"]["observed_date"])
        self.assertEqual(rows["meal_records"]["protein_g"], 0)
        self.assertEqual(rows["meal_records"]["portion"], "half")
        self.assertIsNone(rows["meal_records"]["fat_g"])

    def test_missing_meal(self):
        self.db.execute("DELETE FROM meal_records")
        self.db.commit()
        with self.assertRaises(AuditError):
            list(snapshot_rows(self.path))

    def test_unrecognized_source(self):
        self.db.execute("CREATE TABLE new_data(id text)")
        self.db.commit()
        with self.assertRaises(HistoryConflict):
            list(snapshot_rows(self.path))
