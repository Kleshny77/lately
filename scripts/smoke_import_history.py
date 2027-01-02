"""Run against our own disposable Unix-socket cluster and a local Lately server only."""
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
from urllib.request import Request, build_opener, ProxyHandler

import psycopg
from import_history import HistoryConflict, import_history


def check(ok):
    if not ok:
        raise RuntimeError("Historical meal verification failed")


def exercise(root):
    import socket
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    addr = f"127.0.0.1:{port}"
    token = secrets.token_urlsafe(32)
    url = f"postgresql:///postgres?host={root}&port=58922&sslmode=disable"
    env = dict(PATH=os.environ["PATH"], DAILY_AUTH_MODE="development", DAILY_DATABASE_URL=url,
               DAILY_DEV_TOKEN=token, DAILY_HTTP_ADDR=addr)
    opener = build_opener(ProxyHandler({}))
    server = subprocess.Popen([str(root/"server")], env=env)
    try:
        for _ in range(150):
            check(server.poll() is None)
            try:
                with socket.create_connection(("127.0.0.1", port), timeout=1):
                    break
            except OSError:
                time.sleep(.1)
        def request(path, data=None, bearer=None):
            headers = {"Content-Type":"application/json"}
            if bearer:
                headers["Authorization"] = "Bearer " + bearer
            req = Request("http://" + addr + "/v1/" + path, data=data, headers=headers)
            with opener.open(req, timeout=5) as response:
                return json.load(response)
        bearer = request("auth/sessions", json.dumps({"credential":token}).encode())["access_token"]
        def get(path):
            return request(path, bearer=bearer)
        before = get("sync/snapshot")
        check(get("history/imported") == {"meals":[]})
        record = ("records", ("sample",), dict(id="sample", active=1, kind="meal", observed_date=None))
        meal = ("meal_records", ("sample",), dict(record_id="sample", food="Sample", portion="half", protein_g=0))
        with psycopg.connect(url, autocommit=True) as db:
            db.execute("INSERT INTO account_identities(issuer,subject,account_id) VALUES ('fixture','one','local-development')")
            def apply(rows, subject="one"):
                return import_history(db, "fixture", subject, rows)
            check(apply([record,meal]) == 2)
            for rows,subject in [([record,meal],"missing"),([record],"one"),
                    ([record,("records",("new",),dict(id="new")),("meal_records",("sample",),dict(food="changed"))],"one")]:
                try:
                    apply(rows,subject)
                except HistoryConflict:
                    continue
                raise RuntimeError("Conflict accepted")
            check(apply([record,meal]) == 0)
            check(db.execute("SELECT count(*) FROM inventory_lots").fetchone()==(0,))
        check(get("sync/snapshot")==before)
        check(get("history/imported")=={"meals":[dict(id="sample",date=None,name="Sample",portion="half",
              time=None,calories=None,protein_g=0,fat_g=None,carbs_g=None)]})
    finally:
        server.terminate()
        server.wait(timeout=10)


if __name__ == "__main__":
    for key in list(os.environ):
        if key.startswith("PG"):
            del os.environ[key]
    with tempfile.TemporaryDirectory() as temp:
        root = Path(temp).resolve()
        subprocess.run(["go","build","-o",str(root/"server"),"./cmd/server"],check=True)
        subprocess.run(["initdb","--locale=C","-E","UTF8","-D",str(root/"db")],check=True,stdout=subprocess.DEVNULL)
        ctl = ["pg_ctl","-D",str(root/"db"),"-l",str(root/"log"),"-w"]
        subprocess.run(ctl+["-o",f"-h '' -k {root} -p 58922","start"],check=True)
        try:
            exercise(root)
            print("Historical import and authenticated read verified")
        finally:
            subprocess.run(ctl+["-m","fast","stop"],check=True)
