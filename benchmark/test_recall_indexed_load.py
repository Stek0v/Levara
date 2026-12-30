"""Exercise the stopped SQLite template and the strict embedding replay used for indexed load."""
from contextlib import closing
from pathlib import Path
import shutil
import sqlite3

import bcrypt
import pytest
import requests


def test_indexed_copy_keeps_credentials_and_does_not_seed_unindexed_rows(tmp_path, monkeypatch):
    monkeypatch.syspath_prepend(str(Path(__file__).parent))
    from recall_load import prepare_store

    snapshot = tmp_path / 'seed'
    snapshot.mkdir()
    with closing(sqlite3.connect(snapshot / 'levara.db')) as db:
        db.execute('PRAGMA journal_mode=WAL')
        db.execute('CREATE TABLE users(email TEXT, hashed_password TEXT)')
        db.executemany("INSERT INTO users VALUES(?, 'original')",
                       [(f'owner-{i}@density.invalid',) for i in range(24)])
        db.execute('CREATE TABLE memories(collection_name TEXT)')
        db.execute("INSERT INTO memories VALUES('ready')")
        db.commit()
    template = tmp_path / 'template.db'
    prepare_store(snapshot, template, None, 'local-test', include_large=False)
    arm = tmp_path / 'arm.db'
    shutil.copyfile(template, arm)
    with closing(sqlite3.connect(arm)) as db:
        assert db.execute('SELECT collection_name FROM memories').fetchall() == [('ready',)]
        password_hash, = db.execute('SELECT hashed_password FROM users LIMIT 1').fetchone()
        assert bcrypt.checkpw(b'local-test', password_hash.encode())


def test_replay_returns_exact_bytes_and_refuses_an_unseen_input(monkeypatch):
    from benchmark.recall_embedding_replay import replay_embeddings
    import json

    payload = json.dumps({'data': [{'embedding': [0.125] * 768}]}).encode()
    response = requests.Response()
    response.status_code, response._content = 200, payload
    # Patch only the upstream fetch; use a separate Session against the playback server.
    monkeypatch.setattr(requests, 'post', lambda *a, **kw: response)
    with replay_embeddings('unused', 'encoder', ['visible']) as (url, calls, _), requests.Session() as http:
        assert http.post(url, json={'model': 'encoder', 'input': ['visible']}, timeout=3).content == payload
        wrong = http.post(url, json={'model': 'encoder', 'input': ['absent']}, timeout=3)
        with pytest.raises(requests.HTTPError):
            wrong.raise_for_status()
        assert calls == {'hit': 1, 'miss': 1}


def test_fixed_graph_refuses_background_jobs(tmp_path, monkeypatch):
    monkeypatch.syspath_prepend(str(Path(__file__).parent))
    from recall_load import idle_index_jobs

    path = tmp_path / 'queue.db'
    with closing(sqlite3.connect(path)) as db:
        db.execute('CREATE TABLE memory_index_jobs(status TEXT)')
        db.execute("INSERT INTO memory_index_jobs VALUES('completed')")
        db.commit()
        assert idle_index_jobs(None, path) == {'completed': 1}
        db.execute("INSERT INTO memory_index_jobs VALUES('pending')")
        db.commit()
        with pytest.raises(RuntimeError, match='pending'):
            idle_index_jobs(None, path)
