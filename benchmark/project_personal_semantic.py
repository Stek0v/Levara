#!/usr/bin/env python3
"""Offline Personal C retrieval lab. Use only a local, pinned GGUF and disposable roots."""

from collections import Counter
from contextlib import closing, contextmanager
import hashlib
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
from pathlib import Path
import shutil
import socket
import sqlite3
import subprocess
import sys
from time import perf_counter
import tempfile
from threading import Event, Thread

from project_idle import usage
from project_personal_integrity import (
    control,
    api,
    call,
    digest,
    listing,
    personal,
    process,
    require,
    wait_for,
)

SHA = "6f1bd4ac6c5df7444f9cca7ca36cafe6cfa34cd6f49fefb1e0b4be8143aed8bc"
FULL = "embeddinggemma-2-q8_0"
E5 = "multilingual-e5-base-q8_0-roles"
MODEL = FULL + "-plain-prefix128"
# One target per question. Opaque keys are stable when the subject changes.
CASES = [
    ("Резервная копия базы создаётся каждую ночь в три часа.", "Когда делают бэкап хранилища?"),
    (
        "Вход в кабинет подтверждается одноразовым кодом из приложения.",
        "Как устроен второй фактор авторизации?",
    ),
    (
        "После слияния в основную ветку робот выкладывает сборку на тестовый контур.",
        "Что запускает деплой на стейджинг?",
    ),
    (
        "Закрытие последнего окна освобождает оперативную память проекта.",
        "В какой момент выгружается процесс рабочего каталога?",
    ),
    ("Оповещения о падении сервера получает дежурный инженер.", "Кому приходит сигнал об аварии узла?"),
    (
        "Аудиозаписи встреч расшифровываются локально без отправки в облако.",
        "Где голос из созвона превращается в текст?",
    ),
    (
        "Для возврата денег покупателю достаточно номера заказа.",
        "Что потребуется для возмещения стоимости покупки?",
    ),
    ("Тёмная тема включается автоматически после заката.", "Почему по вечерам интерфейс чернеет?"),
    ("Копии базы старше тридцати суток удаляются по воскресеньям.", "Как долго хранят архивы БД до очистки?"),
    (
        "Забытый пароль меняется по временной ссылке из письма.",
        "Как восстановить доступ, если забыл секретную фразу?",
    ),
    (
        "Выпуск в продуктив требует одобрения двух рецензентов.",
        "Сколько людей согласуют релиз для конечных пользователей?",
    ),
    (
        "При нехватке ОЗУ первыми вытесняются редко используемые страницы кеша.",
        "Чем жертвуют при дефиците оперативной памяти?",
    ),
    (
        "При задержке ответа свыше секунды на панели мониторинга загорается красный индикатор.",
        "Как отображается слишком медленный отклик?",
    ),
    (
        "Видеоконференция ограничена двадцатью участниками.",
        "Сколько человек могут одновременно подключиться к видеозвонку?",
    ),
    (
        "Курьер привозит заказы по будням с девяти утра до шести вечера.",
        "В какое время возможна доставка на дом?",
    ),
    ("Язык меню следует настройкам операционной системы.", "От чего зависит локализация интерфейса?"),
    (
        "Поиск похожих заметок использует косинусную близость векторов.",
        "Как измеряется смысловое сходство записей?",
    ),
    (
        "Точные совпадения имени получают приоритет перед семантическими кандидатами.",
        "Какие результаты ранжируются выше по ключу?",
    ),
    (
        "Реестр содержит только идентификаторы проектов и пути к каталогам.",
        "Что остаётся в центральном списке рабочих пространств?",
    ),
    (
        "Для переноса папки на другой диск нужна квитанция целостности.",
        "Что предъявить при перемещении проекта на новый накопитель?",
    ),
    (
        "История переписки группируется по сессиям и сортируется по времени.",
        "Как организован журнал диалогов?",
    ),
    (
        "Граф связей сохраняет предыдущих владельцев сервиса с датами смены.",
        "Где посмотреть, кто раньше отвечал за компонент?",
    ),
    (
        "Исполнитель задачи продлевает аренду каждые пятнадцать секунд.",
        "Как часто воркер обновляет срок владения заданием?",
    ),
    (
        "Для завершения задачи требуется подтверждение с контрольной суммой артефакта.",
        "Чем доказать выполнение работы?",
    ),
    (
        "Журнал предзаписи синхронизируется с диском до подтверждения операции.",
        "Когда WAL сбрасывается на накопитель?",
    ),
    (
        "Параллельная запись в одну базу разрешена только одному процессу.",
        "How many writers may modify a database at once?",
    ),
    (
        "Снимок векторного графа ускоряет повторное открытие коллекции.",
        "What makes reloading a similarity index faster?",
    ),
    (
        "Для импорта таблиц поддерживается CSV с разделителем в виде запятой.",
        "Which spreadsheet format can be ingested?",
    ),
    (
        "Печать отчётов выполняется в альбомной ориентации на листах А4.",
        "What paper layout do printed reports use?",
    ),
    (
        "Ключи доступа к внешним системам сохраняются в системной связке паролей.",
        "Where are third-party credentials kept?",
    ),
    (
        "Перед выдачей результатов проверяются права пользователя на документ.",
        "When is file read permission enforced?",
    ),
    ("Вложения размером более десяти мегабайт отклоняются.", "How large can an uploaded attachment be?"),
]
REPLACE = [
    (
        "Билеты на поезд покупаются через корпоративное агентство.",
        "Где заказать железнодорожную поездку по работе?",
    ),
    ("Лазерный принтер стоит в комнате рядом с лифтом.", "Куда идти за бумажной распечаткой?"),
    ("Полив растений в теплице запускается датчиком влажности.", "От чего зависит орошение рассады?"),
    ("Фотографии с камеры выгружаются в галерею по беспроводной сети.", "Как снимки попадают в фотоальбом?"),
    (
        "У велосипеда меняют цепь после двух тысяч километров пробега.",
        "Когда обслуживать велосипедную трансмиссию?",
    ),
]


def unit(vector):
    length = math.hypot(*vector)
    require(math.isfinite(length) and length > 0, "invalid embedding")
    return [v / length for v in vector]


def short(vector):
    return unit(vector[:128])


def post(port, texts, name=FULL):
    with closing(HTTPConnection("127.0.0.1", port, timeout=20)) as conn:
        conn.request(
            "POST",
            "/v1/embeddings",
            json.dumps(dict(input=texts, model=name)),
            {"Content-Type": "application/json"},
        )
        response = conn.getresponse()
        data = json.loads(response.read())
        require(response.status == 200 and data["model"] == name, data.get("error", "model mismatch"))
        rows = sorted(data["data"], key=lambda r: r["index"])
        require([r["index"] for r in rows] == list(range(len(texts))), "bad batch")
        require(all(len(r["embedding"]) == 768 for r in rows), "unexpected model dimension")
        return [unit(r["embedding"]) for r in rows]


QUESTIONS = {q for _, q in CASES}


class Adapter(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        require(self.path == "/v1/embeddings" and body["model"] == self.server.name, "unexpected request")
        texts = body["input"]
        if self.server.mode == "e5-legacy":
            # The old binary has no E5 role prompts. Only for this fixed corpus.
            texts = [("query: " if t in QUESTIONS else "passage: ") + t for t in texts]
        start = perf_counter()
        vectors = post(self.server.port_full, texts, self.server.alias)
        if self.server.name in (FULL, E5):
            query, doc = ("query: ", "passage: ") if self.server.name == E5 else (
                "task: search result | query: ", "title: none | text: "
            )
            role = query if texts[0].startswith(query) else doc
            require(all(t.startswith(role) for t in texts), "missing or mixed role prompts")
            texts = [t.removeprefix(role) for t in texts]
            if hasattr(self.server, "query_ms"):
                require(all((t in QUESTIONS) == (role == query) for t in texts), "wrong role")
                if role == query:
                    self.server.query_ms.append((perf_counter() - start) * 1000)
                else:
                    self.server.batches.append(len(texts))
        self.server.calls.extend(texts)
        self.server.full.update(zip(texts, vectors))
        if self.server.hold in texts:
            self.server.waiting.set()
            require(self.server.release.wait(15), "timed out waiting for the in-flight check")
        rows = [dict(index=i, embedding=self.server.project(v)) for i, v in enumerate(vectors)]
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(dict(model=self.server.name, data=rows)).encode())


@contextmanager
def encoder(root, weights, mode):
    with closing(socket.socket()) as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    alias = E5 if mode.startswith("e5") else FULL
    args = [
        shutil.which("llama-server"),
        "-m",
        weights,
        "--offline",
        "--alias",
        alias,
        "--host",
        "127.0.0.1",
        "--port",
        str(port),
        "--embedding",
        "--embd-normalize",
        "2",
        "-ngl",
        "0",
        "-t",
        "2",
        "-c",
        "2048",
        "-b",
        "1024",
        "-ub",
        "1024",
        "-np",
        "2",
        "--no-webui",
        "--no-warmup",
    ]
    if alias == E5:
        args.extend(["--pooling", "mean"])
    with (root / "llama.log").open("w") as log, subprocess.Popen(
        args, cwd=root, env={"HOME": str(root)}, stdout=log, stderr=log
    ) as proc:

        def ready():
            require(proc.poll() is None, (root / "llama.log").read_text()[-500:])
            try:
                with closing(HTTPConnection("127.0.0.1", port, timeout=1)) as conn:
                    conn.request("GET", "/health")
                    return conn.getresponse().status == 200
            except OSError:
                return False

        try:
            wait_for(ready)
            a, b = post(port, ["Проверка соединения", "Северное сияние"], alias)
            require(math.dist(short(a), short(b)) > 0.01, "constant encoder")
            with ThreadingHTTPServer(("127.0.0.1", 0), Adapter) as server:
                server.pid = proc.pid
                server.dim = 128 if mode == "128" else 768
                server.project = short if mode == "128" else lambda x: x
                server.alias, server.mode = alias, mode
                server.name = E5 if alias == E5 else {"128": MODEL, "768": FULL + "-plain768", "gemma": FULL}[mode]
                server.calls, server.full, server.port_full = [], {}, port
                server.hold, server.waiting, server.release = None, Event(), Event()
                Thread(target=server.serve_forever, daemon=True).start()
                try:
                    yield server
                finally:
                    server.shutdown()
        finally:
            proc.terminate()
            try:
                proc.wait(10)
            except subprocess.TimeoutExpired:
                proc.kill()


def rank(keys, wanted):
    return keys.index(wanted) + 1 if wanted in keys else 0


def metrics(ranks):
    return dict(
        n=len(ranks),
        top1=sum(r == 1 for r in ranks),
        top5=sum(0 < r <= 5 for r in ranks),
        recall5=round(sum(0 < r <= 5 for r in ranks) / len(ranks), 4),
        mrr10=round(sum(1 / r for r in ranks if 0 < r <= 10) / len(ranks), 4),
        ranks=ranks,
    )


def run(binary, root, model):
    state, project = root / "state", root / "project"
    project.mkdir()
    dbfile = (project / ".levara/data/levara.db").as_uri() + "?mode=rw"
    url = f"http://127.0.0.1:{model.server_port}/v1/embeddings"
    cases = {f"m{i:02}": row for i, row in enumerate(CASES)}
    ids = {}
    report = {}
    timings = {}
    reads = []
    peak = {"worker": 0, "model": 0}

    def sample():
        cpu = {}
        for role, pid in (("worker", worker), ("model", model.pid)):
            u = usage(pid)
            peak[role] = max(peak[role], u["rss"])
            cpu[role] = u["cpu_s"]
        return cpu

    @contextmanager
    def registry(enabled, mismatch=None):
        args = [binary, "personal", "serve", "-state", state]
        if enabled:
            name = "other" if mismatch == "model" else model.name
            dim = (768 if model.dim == 128 else 128) if mismatch == "dim" else model.dim
            args.extend(["-embed-endpoint", url, "-embed-model", name])
            if name != FULL:
                args.extend(["-embed-dim", str(dim)])
        with process(args, root, {"HOME": str(root)}):
            wait_for(lambda: (state / "registry.sock").is_socket())
            yield

    def jobs():
        with closing(sqlite3.connect(dbfile, uri=True)) as db:
            db.row_factory = sqlite3.Row
            return {r["id"]: dict(r) for r in db.execute("SELECT * FROM memory_index_jobs")}

    def drained(expected):
        def done():
            rows = jobs()
            require(len(rows) == expected, ("job count", len(rows), expected))
            for row in rows.values():
                require(row["attempts"] <= 1 and not row["last_error"], row)
            return all(r["status"] == "completed" and r["attempts"] == 1 for r in rows.values())

        wait_for(done)
        return jobs()

    def save(sock, k):
        call(sock, "save_memory", collection="local", key=k, value=cases[k][0], room="memory", hall="fact")

    def recall(sock, q):
        rows = call(sock, "recall_memory", collection="local", query=q)["results"] or []
        keys = [r["key"] for r in rows]
        require(len(set(keys)) == len(keys), "duplicate recall")
        for r in rows:
            k = r["key"]
            require(k in cases and ids[k] == r["id"] and cases[k][0] == r["value"], ("stale recall", r))
        return keys

    def search(sock, vector, k=10):
        return api(sock, "search", dict(collection="_memories_local", vector=vector, k=k))["results"]

    def evaluate(sock):
        scores = {"mcp": [], "exact128": [], "exact768": []}
        docs = {k: model.full[k + " " + v] for k, (v, _) in cases.items()}
        results = {}
        start_cpu = sample()
        for k, (_, q) in cases.items():
            before = len(model.calls)
            start = perf_counter()
            results[k] = recall(sock, q)
            reads.append((perf_counter() - start) * 1000)
            sample()
            require(model.calls[before:] == [q], "missing query inference")
        for role, value in sample().items():
            key = role + "_read_cpu_ms"
            timings[key] = timings.get(key, 0) + (value - start_cpu[role]) * 1000
        for k, (_, q) in cases.items():
            keys = results[k]
            vec = model.full[q]
            direct = search(sock, model.project(vec), len(ids) + 1)
            require(
                len(direct) == len(cases) and {r["id"] for r in direct} == {ids[key] for key in cases},
                "wrong vector set",
            )
            for r in direct:
                key = r["metadata"]["key"]
                require(
                    ids[key] == r["id"] and r["metadata"]["value"] == cases[key][0],
                    ("stale vector metadata", key),
                )
                expected = math.sumprod(model.project(vec), model.project(docs[key]))
                require(abs(r["score"] - expected) < 1e-4, ("vector mismatch", key, r["score"], expected))
            require(
                [ids[key] for key in keys] == [r["id"] for r in direct[:10]],
                ("MCP vs native", k, keys, direct[:1]),
            )
            scores["mcp"].append(rank(keys, k))
            for name, transform in [("exact128", short), ("exact768", lambda x: x)]:
                query = transform(vec)
                order = sorted(docs, key=lambda key: math.sumprod(query, transform(docs[key])), reverse=True)
                if name == f"exact{model.dim}":
                    require(keys == order[:10], ("unexpected ranking", k, keys, order[:10]))
                scores[name].append(rank(order, k))
        return {name: metrics(values) for name, values in scores.items()}

    def mutate(sock, changes, deletes):
        for k, new in changes.items():
            cases[k] = new
            save(sock, k)
        for k in deletes:
            call(sock, "delete_memory", memory_id=ids[k])
            del cases[k]

    def check_old(sock, original):
        for k, (_, q) in original.items():
            if original[k] != cases.get(k):
                recall(sock, q)  # validates all returned IDs and SQL values, including weak hits

    with registry(False), personal(state, project=str(project)) as sock:
        uid = next(iter(listing(state)))
        raw_vector = [1] + [0] * 127
        api(sock, "insert", dict(id="raw128", vector=raw_vector))
        saves = []
        for k in cases:
            start = perf_counter()
            save(sock, k)
            saves.append((perf_counter() - start) * 1000)
        timings["paused_save_p95_ms"] = sorted(saves)[math.ceil(len(saves) * 0.95) - 1]
        ids.update(
            {
                r["key"]: r["id"]
                for r in call(sock, "list_memories", collection="local", limit=100)["memories"]
            }
        )
        require(ids.keys() == cases.keys(), len(ids))
        report["sql"] = metrics([rank(recall(sock, q), k) for k, (_, q) in cases.items()])
        pending = jobs()
        require(
            len(pending) == len(cases)
            and all(j["attempts"] == 0 and j["status"] == "pending" for j in pending.values()),
            "not paused",
        )
        require(not model.calls, "unexpected inference")

    @contextmanager
    def opened(label):
        nonlocal worker
        model_start = usage(model.pid)["cpu_s"]
        start = perf_counter()
        with personal(state, id=uid) as sock:
            timings[label + "_open_ms"] = (perf_counter() - start) * 1000
            worker = listing(state)[uid]["pid"]
            sample()
            yield sock, start, model_start

    worker = None
    with registry(True), opened("first") as (sock, start, model_start):
        first = drained(len(cases))
        timings["initial_ready_ms"] = (perf_counter() - start) * 1000
        for role, value in sample().items():
            timings[role + "_index_cpu_ms"] = (value - (model_start if role == "model" else 0)) * 1000
        require(
            first.keys() == pending.keys()
            and Counter(model.calls) == Counter(k + " " + v for k, (v, _) in cases.items()),
            "initial jobs changed",
        )
        report["initial"] = evaluate(sock)
        require(
            api(sock, "search", dict(vector=raw_vector))["results"][0]["id"] == "raw128", "lost raw shard"
        )
    for mismatch in (["model"] if model.name == FULL else ["model", "dim"]):
        with registry(True, mismatch):
            try:
                control(state, action="mcp", id=uid)
            except RuntimeError as err:
                require("incompatible memory index" in str(err), str(err))
            else:
                raise RuntimeError("accepted incompatible encoder")
            require(jobs() == first and listing(state)[uid]["pid"] == 0, "mismatch changed state")
    original = cases.copy()
    changes = dict(zip(["m00", "m01", "m02", "m03"], REPLACE[:4]))
    deletes = ["m04", "m05", "m06", "m07"]
    before = len(model.calls)
    with registry(False), personal(state, id=uid) as sock:
        mutate(sock, changes, deletes)
        check_old(sock, original)
        for key in changes:
            require(recall(sock, key)[0] == key, key)
        old = search(sock, model.project(model.full["m00 " + original["m00"][0]]), len(ids) + 1)
        require(
            len(old) == len(cases) - len(changes)
            and {r["id"] for r in old} == {ids[k] for k in cases if k not in changes},
            "stale sidecar results while paused",
        )
        pending = jobs()
        require(
            len(pending) == 40 and first.items() <= pending.items() and len(model.calls) == before, "pause"
        )
        require(
            all(
                r["attempts"] == 0 and r["status"] == "pending" for i, r in pending.items() if i not in first
            ),
            "attempts",
        )
    with registry(True):
        with opened("resume") as (sock, start, _):
            resumed = drained(40)
            timings["resume_ready_ms"] = (perf_counter() - start) * 1000
            require(
                pending.keys() == resumed.keys()
                and Counter(model.calls[before:]) == Counter(k + " " + v for k, (v, _) in changes.items()),
                "resume",
            )
            report["resumed"] = evaluate(sock)
            check_old(sock, original)
            # Delay publication of an actual model response. SQL must already
            # return the new value even when ranking still uses the old vector.
            model.hold = "m08 " + REPLACE[4][0]
            try:
                mutate(sock, {"m08": REPLACE[4]}, ["m09"])
                require(model.waiting.wait(10), "missing in-flight update")
                prior = model.project(model.full["m08 " + original["m08"][0]])
                raw = search(sock, prior, len(ids) + 1)
                require(not {ids["m08"], ids["m09"]}.intersection(r["id"] for r in raw), "stale raw hit")
                require(recall(sock, "m08")[0] == "m08", "new value missing")
                require("m08" not in recall(sock, original["m08"][1]), "stale ranking")
                require("m09" not in recall(sock, original["m09"][1]), "deleted memory returned")
            finally:
                model.release.set()
            final = drained(42)
            require(resumed.items() <= final.items(), "job churn")
            report["online"] = evaluate(sock)
            check_old(sock, original)
        before = len(model.calls)
        with opened("reopen") as (sock, _, __):
            require(jobs() == final and len(model.calls) == before, "replayed completed jobs")
            report["reopened"] = evaluate(sock)
            check_old(sock, original)
            require(jobs() == final and report["reopened"] == report["online"], "reopen drift")
    for role, value in peak.items():
        timings[role + "_sampled_rss_mib"] = value / (1024**2)
    for pct in (50, 95, 99):
        timings[f"read_p{pct}_ms"] = sorted(reads)[math.ceil(len(reads) * pct / 100) - 1]
    report["timings"] = {k: round(v, 3) for k, v in timings.items()}
    report.update(
        reads=len(reads),
        jobs=len(final),
        attempts=sum(j["attempts"] for j in final.values()),
        final_vectors=len(cases),
        paused_raw_stale=0,
        inflight_sql_fresh=True,
        old_queries_checked=10,
    )
    return report


if __name__ == "__main__":
    binary, weights = map(lambda arg: Path(arg).resolve(strict=True), sys.argv[1:3])
    mode = sys.argv[3] if len(sys.argv) > 3 else "128"
    require(mode in ("128", "768", "gemma"), "expected 128, 768 or gemma")
    require(shutil.which("llama-server") and binary.is_file(), "missing executable")
    with weights.open("rb") as f:
        require(hashlib.file_digest(f, "sha256").hexdigest() == SHA, "unexpected GGUF")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="lv-sem-") as tmp:
        root = Path(tmp)
        with encoder(root, weights, mode) as server:
            results = run(binary, root, server)
        results.update(
            model=server.name,
            dim=server.dim,
            gguf_sha256=SHA,
            server_sha256=digest(binary.read_bytes()),
            stand_sha256=digest(Path(__file__).read_bytes()),
        )
        print(json.dumps(results))
