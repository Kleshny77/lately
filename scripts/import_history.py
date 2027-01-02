"""Transactional sink for a complete, validated historical snapshot.

The cutover operator supplies a trusted source reader and the confirmed issuer
and subject. No live meal, inventory or sync commands are replayed.
"""
import json
from decimal import Decimal
from audit_prime_meals import exported_meals

EXCLUDED = set("""
health_aggregate_revisions health_daily health_deleted_samples health_sync_state
native_requests nutrition_requests packaging_analyses pantry_chain_steps pantry_chains
product_match_jobs schema_migrations sheet_auxiliary_versions snapshot_mutations state versions
""".split())


class HistoryConflict(Exception):
    pass


def encode(value):
    return json.dumps(value, allow_nan=False, sort_keys=True, ensure_ascii=False, separators=(",", ":"))


def exact(value):
    return json.loads(value, parse_float=Decimal, parse_int=Decimal)


def import_history(db, issuer, subject, rows):
    """rows is an iterable of (table, original primary key tuple, original fields)."""
    if not issuer or not subject:
        raise HistoryConflict("Owner missing")
    with db.transaction():
        identity = db.execute("""
            SELECT a.id FROM public.accounts a JOIN public.account_identities i
              ON i.account_id=a.id WHERE i.issuer=%s AND i.subject=%s
            FOR UPDATE OF a,i
        """, (issuer, subject)).fetchall()
        if len(identity) != 1:
            raise HistoryConflict("Unknown owner")
        owner = identity[0][0]
        db.execute("""
            CREATE TABLE IF NOT EXISTS public.imported_history (
                account_id text NOT NULL REFERENCES public.accounts(id),
                source_table text NOT NULL, source_id text NOT NULL,
                payload jsonb NOT NULL CHECK (jsonb_typeof(payload)='object'),
                PRIMARY KEY(account_id,source_table,source_id)
            )
        """)
        db.execute("LOCK TABLE public.imported_history IN SHARE ROW EXCLUSIVE MODE")
        db.execute("""CREATE TEMP TABLE incoming_history (
            source_table text NOT NULL, source_id text NOT NULL, payload jsonb NOT NULL,
            PRIMARY KEY(source_table,source_id)) ON COMMIT DROP""")
        expected = {}
        with db.cursor().copy("COPY pg_temp.incoming_history FROM STDIN") as cp:
            for table, key, fields in rows:
                if not table or not key or None in key or not isinstance(fields, dict):
                    raise HistoryConflict("Invalid historical row")
                identifier = encode(key)
                payload = encode(fields)
                expected[table, identifier] = exact(payload)
                cp.write_row((table, identifier, payload))
        if not expected:
            raise HistoryConflict("Empty snapshot")
        if db.execute("""
            SELECT 1 FROM public.imported_history h
            LEFT JOIN pg_temp.incoming_history s USING(source_table,source_id)
            WHERE h.account_id=%s AND h.payload IS DISTINCT FROM s.payload LIMIT 1
        """, (owner,)).fetchone():
            raise HistoryConflict("Missing or changed history")
        inserted = db.execute("""
            INSERT INTO public.imported_history(account_id,source_table,source_id,payload)
            SELECT %s,source_table,source_id,payload FROM pg_temp.incoming_history
            ON CONFLICT (account_id,source_table,source_id) DO NOTHING
        """, (owner,)).rowcount
        actual = db.execute("""SELECT source_table,source_id,payload::text
            FROM public.imported_history WHERE account_id=%s""", (owner,))
        if {(t,k):exact(v) for t,k,v in actual} != expected:
            raise HistoryConflict("Readback mismatch")
        return inserted


def snapshot_rows(path):
    """Read an offline SQLite backup, never the active database or an open WAL."""
    from contextlib import closing
    from pathlib import Path
    import sqlite3

    path = Path(path).resolve(strict=True)
    if not path.is_file() or any(Path(str(path) + suffix).exists() for suffix in ("-wal", "-journal")):
        raise HistoryConflict("Expected an offline backup")
    schema = json.loads(Path(__file__).with_name("history_schema.json").read_text())
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)) as src:
        src.execute("PRAGMA trusted_schema=OFF")
        src.execute("BEGIN")
        if src.execute("PRAGMA integrity_check").fetchall() != [("ok",)] or src.execute("PRAGMA foreign_key_check").fetchone():
            raise HistoryConflict("Source integrity check failed")
        tables = {r[0] for r in src.execute("SELECT name FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'")}
        if tables - EXCLUDED != set(schema) or src.execute(
            "SELECT 1 FROM sqlite_schema WHERE type='view' OR upper(sql) LIKE 'CREATE VIRTUAL%'"
        ).fetchone():
            raise HistoryConflict("Unexpected source tables")
        meals = {"records": [], "meal_records": []}
        for table, spec in schema.items():
            meta = src.execute(f'PRAGMA table_xinfo("{table}")').fetchall()
            keys = [r[1] for r in sorted(meta, key=lambda x: x[5]) if r[5]]
            names = [r[1] for r in meta if table != "private_attachments" or r[1] not in ("ciphertext", "source_file_id")]
            if names != spec["columns"] or keys != spec["key"] or not keys:
                raise HistoryConflict("Unexpected source schema")
            cols = ",".join(f'"{name}"' for name in spec["columns"])
            for row in src.execute(f'SELECT {cols} FROM "{table}"'):
                values = dict(zip(names, row))
                if table in meals:
                    meals[table].append(json.loads(encode(values), parse_float=Decimal))
                yield table, tuple(values[name] for name in keys), values
        # Exhaust the audit before the transaction can publish any rows.
        for _ in exported_meals(meals):
            pass
