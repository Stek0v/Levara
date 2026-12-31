"""Prepare the private, paired Personal benchmark. Never commit the output."""

from contextlib import closing
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import random
import sys
import tempfile

from project_personal_integrity import require
from project_personal_semantic import encoder, SHA
from retrieval_quality import ROOT, digest, supports

E5_SHA = "548c31b068947aa26b86c8bbfc1f2fabe5233f6d0e1241319832b20a01e5968a"
# Fixed before inference. Keys are positions in the de-identified export.
MEMORY = {
    0: "Почему после сжатия маленькой базы при выходе терялось покрытие снимком?",
    1: "Как подача двух текстов сразу влияла на скорость ответа локальной модели на малине?",
    2: "Существует ли общая квота на кодировщик между процессами разных проектов?",
    8: "Почему при возврате к предыдущей редакции старый работник мог ошибочно подтвердить новое задание?",
    9: "Что можно отпустить до завершения записи на диск, не нарушив защиту публикации?",
    10: "Из-за чего параллельные сохранения одного ключа могли считаться первичными?",
    11: "Что показала попытка запоминать векторы повторяющихся вопросов?",
    12: "Зачем проверять соответствие энкодера коллекции, когда он всего один?",
    13: "Когда можно пропустить синхронизацию временного файла при фоновой пересборке?",
    15: "Как переиспользовать соседей живых вершин без повторного поиска?",
    18: "Почему при восстановлении важны промежуточные замены и порядок операций?",
    19: "Что заставляло другие коллекции ждать при изменении счётчика во время перестроения?",
    21: "Сколько неиспользуемых слотов нужно накопить, прежде чем запускать очистку графа?",
    22: "Куда уходит память, когда все документы уже удалены?",
    23: "Как сократили время завершения нескольких открытых коллекций?",
    24: "Чем разбудить фоновый обработчик сразу после сохранения факта?",
    25: "Почему первое добавление в холодный индекс тормозило другие изменения SQL?",
    28: "Почему поиск по дочерним фрагментам не давал выгрузить родителя?",
    31: "Что дали блоки по 2730 элементов при переходе на высокую размерность?",
    33: "Как избавились от сортировки больших текстовых полей во временной таблице?",
    35: "How can the migrator bound its vector working set without losing graph topology?",
    38: "Как переключают индекс и очередь при офлайн-конвертации с возможностью отката?",
    39: "Почему в новых результатах мог использоваться вектор прежней версии записи?",
    41: "Почему при выключенной модели новые тексты не попадали в очередь?",
    42: "С чем сравнивать перенесённый каталог, чтобы убедиться в полноте копии?",
    43: "Какие подсистемы удалось вернуть из полной копии после аварии на Mac?",
    45: "Как ведёт себя старое ребро на точной временной границе в поиске пути?",
    48: "Почему разные диалекты базы опасно выбирать в одном процессе?",
    49: "Какой общий риск остаётся при отложенной загрузке индексов варианта A?",
    51: "Зачем объединять повторные пустые проверки при поиске без строк памяти?",
    54: "Нужна ли пауза перед синхронизацией журнала для последовательного клиента?",
    60: "Как убрать эксклюзивную блокировку при неизменном числе записей?",
    63: "Какая лишняя работа выполнялась при полном совпадении журнала со снимком v3?",
    65: "Как объединять близкие векторы без привязки к порядку добавления?",
    71: "Почему обычный конец файла недостаточен для проверки потокового снимка?",
    73: "Какие два отказа удалось получить на заполненном томе HFS+?",
    75: "Почему нумерация вершин не совпадает с записями после уплотнения журнала?",
    77: "Чем опасны сохранённые ссылки на лексический индекс при выгрузке?",
    79: "При каком сценарии пакетной записи через gRPC текст мог появиться повторно?",
}


def tokens(port, text):
    with closing(HTTPConnection("127.0.0.1", port, timeout=10)) as conn:
        conn.request(
            "POST",
            "/tokenize",
            json.dumps(dict(content=text, add_special=True)),
            {"Content-Type": "application/json"},
        )
        response = conn.getresponse()
        require(response.status == 200, "tokenizer unavailable")
        return len(json.loads(response.read())["tokens"])


def prepare(private, gemma, e5, dest):
    for path, sha in ((gemma, SHA), (e5, E5_SHA)):
        require(digest(path.read_bytes()) == sha, "weights mismatch")
    values = json.loads(private.read_bytes())
    require(
        len(values) == 84
        and digest(
            json.dumps(values, ensure_ascii=False, separators=(",", ":")).encode()
        )
        == "453d08c8b30806b41904894bc146c8e89f1cc88607425fcab8f8772d271ee043",
        "unexpected export or order",
    )
    source = json.loads(
        Path(__file__).with_name("retrieval_quality_holdout_cases.json").read_bytes()
    )
    records = {"memory": {f"m{i:02}": v for i, v in enumerate(values)}, "docs": {}}
    questions = [["memory", f"m{i:02}", q, [f"m{i:02}"]] for i, q in MEMORY.items()]
    lengths = {}
    hashes = {}
    with (
        tempfile.TemporaryDirectory() as tmp,
        encoder(Path(tmp), gemma, "gemma") as g,
        tempfile.TemporaryDirectory() as tmp2,
        encoder(Path(tmp2), e5, "e5") as e,
    ):

        def sizes(key, value):
            text = key + " " + value
            return [
                tokens(g.port_full, "title: none | text: " + text),
                tokens(e.port_full, "passage: " + text),
            ]

        for key, value in records["memory"].items():
            lengths[key] = sizes(key, value)
        for i, path in enumerate(source["documents"]):
            raw = (ROOT / path).read_bytes()
            hashes[path] = digest(raw)
            words = raw.decode().split()
            start = 0
            while start < len(words):
                key = f"d{i:02}-{start}"
                end = min(len(words), start + 170)
                while True:
                    value = " ".join(words[start:end])
                    length = sizes(key, value)
                    if max(length) <= 500:
                        break
                    end -= 10
                    require(end > start, "word exceeds budget")
                records["docs"][key] = value
                lengths[key] = length
                if end == len(words):
                    break
                start += min(120, max(1, (end - start) * 7 // 10))
        for i, value in enumerate(values[:64]):
            require(max(sizes(f"w{i % 32:02}", value)) <= 500, "writer too long")
    require(max(map(max, lengths.values())) <= 500, "overflow")
    excluded = []
    for case in source["cases"]:
        keys = [
            key
            for key, v in records["docs"].items()
            if key.startswith("d%02d-" % case["doc"])
            and supports(v, case["answer_all"])
        ]
        if not keys:
            require(
                not supports(
                    (ROOT / source["documents"][case["doc"]]).read_text(),
                    case["answer_all"],
                ),
                "window lost answer",
            )
            excluded.append(case["id"])
            continue
        questions.append(["docs", case["id"], case["query"], keys])
    require(len(questions) == 96 and len(excluded) == 2, excluded)
    random.Random(42).shuffle(questions)
    manifest = dict(
        sources=hashes,
        excluded=excluded,
        counts={k: len(v) for k, v in records.items()},
        tokens={
            m: dict(
                max=max(x[i] for x in lengths.values()),
                total=sum(x[i] for x in lengths.values()),
            )
            for i, m in enumerate(("gemma", "e5"))
        },
    )
    # The corpus contains real memory even when the caller uses umask 022.
    fd = os.open(dest, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(
            dict(records=records, questions=questions, manifest=manifest),
            f,
            ensure_ascii=False,
        )
    print({k: v for k, v in manifest.items() if k != "sources"})


if __name__ == "__main__":
    prepare(*map(Path, sys.argv[1:]))
