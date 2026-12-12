# Быстрый старт Levara

Сначала запустите долговечную память с SQLite, затем добавьте модель для
семантического поиска. Полный справочник запуска: [getting started](../user/getting-started.md).
Эти команды описывают исходный код, а не состояние чужого сервера.

Если помощник уже подключён, [начните с двух чатов](../user/explainer.md#память-в-двух-чатах) без терминала.

## 1. Собрать и запустить

Нужна версия Go из [go.mod](../../go.mod). Для повторения примера выбрана
ветка v3 с AUTO и PRECISE. Если она уже открыта, начните с `make build`.

```bash
git clone --branch codex/v3-webui-audit https://github.com/Stek0v/Levara.git
cd Levara
make build
LEVARA_PROFILE=personal LEVARA_MCP_TOOLSET=core DB_PROVIDER=sqlite DB_PATH="$PWD/data/levara.db" \
./levara-server -profile=standalone -host=127.0.0.1 -port=8080 \
  -grpc-port=0 -dim=768 -data-dir="$PWD/data"
```

Это локальный сервер без аутентификации; он слушает loopback. SQL задан явно:
один `-profile=standalone` не создаёт SQL-базу автоматически. Для команды и
удалённых клиентов используйте [team tutorial](04-team-deploy.md).

Во втором терминале из корня репозитория:

```bash
export LEVARA_URL=http://127.0.0.1:8080/api/v1
./levara health --details
```

В `/health/details` проверьте `services.database.status=connected` и
`provider=sqlite`. Для этого упражнения модель не требуется. Набор `core`
даёт 13 инструментов на `/mcp`. Если убрать обе переменные `LEVARA_PROFILE`
и `LEVARA_MCP_TOOLSET`, сервер по умолчанию предложит `full`.

## 2. Сохранить и вспомнить

Используйте пустую учебную коллекцию. Повторная запись с тем же ключом может заменить существующую.

```bash
curl -fsS http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save_memory","arguments":{"collection":"tutorial","room":"onboarding","hall":"fact","key":"first-memory","value":"Учебная память хранится в SQLite."}}}'

curl -fsS http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"recall_memory","arguments":{"collection":"tutorial","query":"SQLite"}}}'
```

Проверьте ключ `first-memory` и отсутствие `error` / `result.isError`.
HTTP 200 не исключает ошибку MCP-инструмента. Это лексический пример без моделей;
семантическое совпадение другими словами требует embeddings и готового индекса.
Повторный запуск с тем же `DB_PATH` сохраняет запись.

В агентской сессии последовательность — `set_context`, `wake_up`, затем recall
нужной темы. Независимые sessionless HTTP-вызовы, как выше, должны каждый явно
задавать collection. `room` означает тему, `hall` — вид знания; не сохраняйте
код, пароли и временный TODO как долговечную память.

## 3. Подключить агента и документы

[Agent integration](02-agent-integration.md) показывает, как аккуратно добавить
MCP-конфигурацию в существующий файл. Endpoint MCP — `/mcp`, REST/CLI base —
`/api/v1`. WebUI запускается отдельно на порту 3000, см. [WebUI](../../webui/README.md).

После [настройки эмбеддингов](../user/getting-started.md#add-semantic-document-search)
проверьте поиск без генеративной модели. Для нового учебного набора в Bash
потребуются `curl` и `jq`. Используйте изолированный локальный сервер.

```bash
export LEVARA_URL=http://127.0.0.1:8080/api/v1
./levara add 'Срок возврата товара Acme составляет 14 дней. Возьмите чек.' --dataset=demo
DATASET_ID=$(curl -fsS "$LEVARA_URL/datasets" |
  jq -er '[.[] | select(.name=="demo")] | if length==1 then .[0].id else error("check dataset") end')
RUN_ID=$(curl -fsS "$LEVARA_URL/cognify" -H 'Content-Type: application/json' \
  -d "$(jq -n --arg id "${DATASET_ID:?}" '{datasets:[$id],collection:"demo",skip_graph:true}')" |
  jq -er '.pipeline_run_id')
curl -fsS "$LEVARA_URL/cognify/${RUN_ID:?}/status" | jq '{status,message,chunks_created}'
```

Повторяйте последнюю команду до `COMPLETED`. Для нового примера ожидается
`chunks_created` больше нуля. Если текст короче 50 символов, стандартное
разбиение REST может не создать ни одного фрагмента. При `FAILED` изучите `message`.
Если запустить `levara cognify --wait`, CLI запросит также извлечение графа.
Без LLM этот шаг может завершиться ошибкой. Здесь граф отключён явно.

```bash
./levara search 'Acme' --collection=demo --type=CHUNKS_LEXICAL --top-k=5
./levara search 'До какого числа можно вернуть заказ?' --collection=demo --type=HYBRID --top-k=5
```

В обоих случаях проверьте, что найден текст про 14 дней. Для сравнения с
[PRECISE](../user/search-strategies-guide.md#точный-поиск-с-minilm) подключите MiniLM
и повторите второй запрос с `--type=PRECISE`.

Для файла используйте `add --file=./report.pdf --dataset=reports`.
Флаги CLI со значением пишутся `--key=value`, глобальные `--url` и `--token`
ставятся перед командой. Справка — `./levara help`.

## Дальше

- [Какой режим выбрать и что означает ответ](../user/operating-modes.ru.md).

- [Первая память](01-first-memory.md) — scope и восстановление.
- [База документов](03-knowledge-base.md) — ingestion → processing → search.
- [Работа с документами](../user/document-management.md) — оригиналы, ошибки и индивидуальный доступ.
- [Профили](../operations/profile-presets.md) — personal, solo_pro, team, enterprise.
- [LDAP/AD и SSO](../enterprise/enterprise-identity.md) — поддерживаемые интеграции и пробелы.
- [Проверки](../testing/README.md) — тесты без live-сервисов и отдельные интеграционные сценарии.
