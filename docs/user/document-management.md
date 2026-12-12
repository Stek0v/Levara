# Документы: загрузка, обработка, скачивание и права

_Загрузка и поиск сверены 12 декабря 2026 года. [Схема обработки](features-guide.md#ingestion-и-cognify)._

Документ хранится как запись `data`. Набор данных
(dataset, в WebUI также «проект») связывает документы и определяет выдачу
прав. Векторная коллекция содержит результаты обработки. Имя коллекции,
имя файла и теги сами по себе не дают разрешения на чтение.

## Можно ли поделиться отдельным документом

REST API, CLI и WebUI могут выдать пользователю или группе организации доступ
к одной связке `dataset_id + data_id`. Document ACL проверяет tenant boundary,
активность principal, роль, CAS revision, revoke и вложенное членство групп.
Список получателей строится только из активных пользователей и групп tenant
точно зарегистрированного документа и доступен только его менеджеру.

| Получатель / действие | Текущее поведение |
|---|---|
| Существующий пользователь | Набор — по email через WebUI/REST; документ — через tenant-scoped selector в WebUI или immutable user ID в CLI/REST |
| Группа организации / AD | WebUI/CLI/REST принимают group ID из tenant документа; состав задаётся document-group API/CLI или provisioned SCIM membership |
| Только один файл в общем наборе | Grant/revoke через document REST API не открывает остальные файлы набора |
| Запрет передачи вне организации | Document policy отклоняет user/group principal другого tenant; legacy dataset grant остаётся отдельным контрактом |
| Анонимная внешняя ссылка | Не является сценарием внутренней ACL |
| Отзыв grant | Закрывает последующие metadata/raw/artifact/search/graph запросы к зарегистрированному документу |
| Уже скачанная копия | Не отзывается |
| URL зарегистрированного документа | Metadata возвращает авторизованный `/raw` proxy; скопированный внешний presigned URL живёт до собственного expiry |

При работе с конфиденциальными материалами выбирайте явно созданный
приватный набор и проверяйте его ID. Legacy-наборы с пустым owner считаются
публичными. Не используйте отсутствие аутентификации для проверки изоляции:
это режим разработки с другим поведением политик.

## Роли набора

| Роль | Чтение / поиск | Загрузка / изменение / удаление набора | Управление grants |
|---|---|---|---|
| viewer | Да | Нет | Нет |
| editor | Да | Да, включая удаление набора | Нет |
| admin share | Да | Да | Да |
| owner / superuser | Да | Да | Да |

API-ключ дополнительно ограничивает действия собственными permissions.
Grant не повышает read-only ключ до write. Сейчас удаление отдельной связи
файла и всего набора проверяется как write, поэтому editor может удалить
набор. Если это слишком широкое полномочие, выдавайте viewer. Разделение
редактирования и удаления требует изменения модели действий.

## Через WebUI

WebUI запускается отдельным Next.js сервисом; параметры подключения — в
[webui-operations](../operations/webui-operations.md). Войдите локальным пользователем,
чьи права проверяете; наличие внешнего SSO token не заменяет browser login.

1. Откройте «Проекты» / Datasets. Создайте приватный набор с понятным
   уникальным именем либо выберите доступный набор в Target dataset.
   Существующий набор отправляется по ID, что важно для editor share.
2. Выберите один или несколько файлов либо перетащите их в область
   загрузки. Пока batch загружается/обрабатывается, новый batch недоступен;
   это исключает смешение результатов разных запусков.
3. WebUI запускает cognify автоматически с `skip_graph:true`. Дождитесь
   Ready to search, подтверждённого завершённым run. Ошибка извлечения,
   запуска или получения статуса отображается с причиной; после неё можно
   повторно выбрать тот же файл. Сохранение файла и готовность поиска —
   разные этапы.
4. Откройте набор: проверьте список, размер, статус обработки нужной
   коллекции; скачайте оригинал кнопкой Download original. Запрос проходит
   через API с текущими credentials. Legacy-загрузка могла не сохранить
   исходные байты — проверьте формат скачанного файла.
5. В общей панели доступа задайте email и роль для всего набора. Для одного
   файла нажмите «Доступ» в его строке, при необходимости включите отдельную
   restricted-policy, выберите пользователя или группу tenant и роль. При
   concurrent изменении панель обновит ACL revision и попросит повторить действие.
6. Проверьте доступ в отдельной сессии получателя: список, скачивание и
   поисковый факт. Отзовите grant и повторите те же запросы. Проверка должна
   включать lifecycle ограничения A12–A14 и проверки graph/MCP прав A15/A17.
7. Удаление записи убирает её связь с набором. Перед использованием
   удаления как границы конфиденциальности прочитайте ограничения lifecycle
   ниже: скрытие строки в UI не гарантирует очистку поисковых производных.

При смене вкладки/закрытии браузера фоновой обработкой продолжает управлять
сервер. Локальная история batch в компоненте UI не является постоянной
очередью заданий; используйте run ID и состояние набора для диагностики.

## Быстрый сценарий через консоль

Примеры используют существующий сервер с обязательной аутентификацией.
`LEVARA_TOKEN` — JWT локального/SSO пользователя. Для API-ключа замените
`Authorization: Bearer ...` на `X-API-Key: ...`; его read/write permission
остаётся дополнительным ограничением. Нужен `curl`, для выбора ID из JSON —
установленный `jq`.

```sh
export LEVARA_URL='https://levara.example.org'
DATASET_ID=$(curl --fail-with-body -sS \
  -H "Authorization: Bearer $LEVARA_TOKEN" -H 'Content-Type: application/json' \
  --data '{"name":"finance-pilot-document-001"}' \
  "$LEVARA_URL/api/v1/datasets" | jq -er '.id')

curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  -F "dataset_id=$DATASET_ID" -F 'data=@./report.pdf' \
  "$LEVARA_URL/api/v1/add"

curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data"
```

Список data сейчас возвращает массив целиком; сервер не применяет page/limit.
Для больших наборов нужна серверная пагинация.

Имя набора должно быть уникальным: SQL-схема имеет глобальную уникальность
name. Сохраните `dataset_id` ответа и проверяйте его при последующих
операциях. Multipart поддерживает несколько полей `data`. JSON-вариант
для текста:

```sh
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  -H 'Content-Type: application/json; charset=utf-8' \
  --data "$(jq -n --arg id "$DATASET_ID" --arg text 'Отчёт за квартал. Выручка составила 123 миллиона рублей, расходы составили 90 миллионов рублей.' \
    '{dataset_id:$id,data:$text}')" "$LEVARA_URL/api/v1/add"
```

Загрузка сохраняет материал; поисковая обработка запускается отдельно:

```sh
RUN_ID=$(curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  -H 'Content-Type: application/json' \
  --data "$(jq -n --arg id "$DATASET_ID" \
    '{datasets:[$id],collection:"finance-pilot",skip_graph:true}')" \
  "$LEVARA_URL/api/v1/cognify" | jq -er '.pipeline_run_id')
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/cognify/$RUN_ID/status"
```

Дождитесь `COMPLETED`. При `FAILED` сохраните описание ошибки,
исправьте причину и повторите обработку. Не считайте наличие `run_id` или
HTTP 200 доказательством готовности поиска. `skip_graph:true` отключает
построение графа, но не требование доступного embedding provider.
У короткого текста стандартное разбиение REST может оставить ноль фрагментов
даже при `COMPLETED`. В этом режиме минимальный размер объединённого
абзаца равен 50 символам. Для нового документа проверьте `chunks_created`,
затем найдите контрольную фразу в нужной коллекции.

Run status показывает выполнение worker, а готовность чтения дополнительно
требует актуальной publication для текущих source revision/hash. После замены
исходника старый `COMPLETED` не считается готовностью нового содержимого.
Повторная обработка того же source получает новый server attempt: поздний worker
предыдущего запуска не может заменить новую publication. Publication и точный
`COMPLETED` фиксируются одной SQL-транзакцией. Если повторный запуск падает,
последняя успешная publication остаётся доступной.
Legacy-значения, сохранённые только в общем `data.pipeline_status`, не имеют
dataset provenance и после обновления намеренно показываются как неизвестные.
Такие документы нужно повторно обработать, чтобы создать точный статус.

```sh
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"query_text":"выручка","collection":"finance-pilot","query_type":"BM25","top_k":5}' \
  "$LEVARA_URL/api/v1/search/text"
```

Проверяйте в найденном тексте заранее известный факт и источник, затем
повторите запрос токеном пользователя без grant: документ отсутствует.
Пустой результат сам по себе не доказывает корректность ACL: сначала
положительный контроль владельцем должен действительно найти документ.

## Встроенный CLI

Команда `cognify` в этом примере запускает полный процесс с извлечением
графа. Если LLM не настроена, для индексации используйте REST-запрос
`skip_graph:true` выше. При `FAILED` проверьте этап и сообщение об ошибке.

```sh
levara --url="$LEVARA_URL/api/v1" add --file=./report.pdf --dataset=finance-pilot-document-001
levara --url="$LEVARA_URL/api/v1" add 'Отчёт за квартал. Выручка составила 123 миллиона рублей, расходы составили 90 миллионов рублей.' --dataset=finance-pilot-document-001
levara --url="$LEVARA_URL/api/v1" cognify --dataset=finance-pilot-document-001 --collection=finance-pilot --wait
levara --url="$LEVARA_URL/api/v1" documents recipients "$DATASET_ID" "$DOCUMENT_ID"
levara --url="$LEVARA_URL/api/v1" documents grant "$DATASET_ID" "$DOCUMENT_ID" user "$USER_ID" viewer
levara --url="$LEVARA_URL/api/v1" documents shared
```

В отличие от curl-примеров выше CLI ожидает base URL уже с `/api/v1`;
здесь он передан явно, token читается из `LEVARA_TOKEN`.
`add --dataset` принимает имя; `cognify --dataset` разрешает точное имя или
ID через список доступных наборов. Если аргумент означает путь, применяйте
`--file=`: для совместимости несуществующий позиционный путь остаётся
обычным текстом. Ошибка HTTP, некорректный JSON или отсутствие обязательных
полей ответа завершают команду с ненулевым кодом. Подкоманды `documents`
поддерживают `policy`, `register`, `recipients`, `shared`, `grant`, `revoke`,
`group-create` и `group-members`; grant/revoke и замена состава группы сначала
читают текущую revision, а server CAS по-прежнему может вернуть конфликт.

## Загрузка через gRPC

`IngestData` принимает от 1 до 100 элементов и загружает их в один dataset.
Укажите `dataset_id`, `dataset_name` либо одно согласованное `dataset_name` в
элементах. Для существующего dataset достаточно ID: coordinator проверяет его
вместе с правами и не подставляет имя `default`. Каждый элемент обязан содержать
ровно одно из `text` и `file_data`;
смешанные имена dataset, пустой элемент и двойной payload отклоняются до первого
Save. `owner_id` и `storage_path` оставлены только для wire compatibility:
в authenticated режиме owner берётся из проверенной identity, а storage — из
конфигурации сервера. Непустой `postgres_dsn` отклоняется.

В authenticated режиме с metadata DB batch использует тот же authorized ingest
coordinator, что REST/MCP. Ошибка любого Save не публикует SQL metadata и
очищает приватные объекты попытки; отмена запроса также не позволяет поздно
завершившемуся backend опубликовать результат. Trusted-local compatibility без
metadata DB записывает объекты напрямую: journal и batch cleanup в этом режиме
не гарантируются. `InvalidArgument`, `PermissionDenied`, `NotFound`,
`FailedPrecondition`, `Canceled`, `DeadlineExceeded` и `Unavailable` различают
класс отказа без возврата внутренней ошибки.
Authenticated response не возвращает внутренний `file://` или object key;
чтение опубликованного документа выполняется через document API с его ACL.

`CognifyDocuments` обрабатывает сохранённые документы через общий HTTP/MCP
runner. Передайте `dataset_id`, `document_id`, текущие `source_revision` и
`raw_content_hash` из document API. Batch содержит 1–100 источников; точные
дубликаты сворачиваются, разные proof одной пары отклоняются. Нужны JWT и
writer/editor права на каждый источник; metadata DB, непустой embedding endpoint
и vector collection store обязательны. Созданный embed client без endpoint
не заменяет настройку: RPC вернёт `Unavailable` до Load/claim. `mode` по умолчанию `rag`; `graph` требует настроенного серверного
LLM. Endpoint, storage и provider credentials клиент не задаёт.

Локальный пример из корня репозитория с установленными `grpcurl` и `jq`:

```sh
# Документ уже загружен; значения SOURCE_REVISION и RAW_HASH взяты из
# GET /api/v1/datasets/$DATASET_ID/data для выбранного DOCUMENT_ID.
jq -n --arg ds "$DATASET_ID" --arg doc "$DOCUMENT_ID" \
  --argjson rev "$SOURCE_REVISION" --arg hash "$RAW_HASH" \
  '{documents:[{dataset_id:$ds,document_id:$doc,source_revision:$rev,raw_content_hash:$hash}],collection:"finance-pilot",mode:"rag"}' |
grpcurl -plaintext -import-path proto -proto levara.proto \
  -H "authorization: Bearer $LEVARA_TOKEN" -H "x-tenant-id: $TENANT_ID" \
  -d @ 127.0.0.1:50051 levara.v1.LevaraService/CognifyDocuments
```

Сохраните `pipeline_run_id` первого полученного кадра. Наблюдение можно
возобновить отдельным stream:

```sh
jq -n --arg id "$RUN_ID" '{pipeline_run_id:$id}' |
grpcurl -plaintext -import-path proto -proto levara.proto \
  -H "authorization: Bearer $LEVARA_TOKEN" -H "x-tenant-id: $TENANT_ID" \
  -d @ 127.0.0.1:50051 levara.v1.LevaraService/CognifyDocumentsStatus
```

Кадр содержит состояние, stage, counters и server-resolved source proof.
Неизвестный/чужой run и потеря доступа к любому источнику дают `NotFound`.
При сбое batch успешно завершённые документы сохраняют публикации; run получает
`FAILED`, остальные документы — точный terminal status. Внутренние backend
errors в status stream не возвращаются.

Настройка: включите listener `-grpc-host=127.0.0.1 -grpc-port=50051`, metadata
SQLite/PostgreSQL и `-require-auth`; embedding dimension должна совпадать с
`-dim`. Для выбранного tenant укажите ровно один `x-tenant-id`; без selector
используется первый tenant пользователя. Даже superuser обязан состоять в
выбранном tenant. Контекст подготовки ограничен 30 секундами, observer — 30 минутами;
принятый job использует `BACKGROUND_TASK_TIMEOUT_MS` (default 30 минут).

Отключение или deadline stream прекращает наблюдение; принятый job продолжает
работу с повторными проверками credential/source/ACL. Команды отмены job пока
нет. Потеря первого ответа может скрыть принятый run ID: startup не обещает
exactly-once. Registry хранится в памяти процесса и исчезает после restart/TTL;
publication/status документов сохраняются в SQL. Batch не задаёт общего лимита
raw bytes; большие файлы требуют отдельного ресурсного прогона.

`PipelineCognify` сохраняет прежний raw-collection контракт и при required auth
требует active global superuser. Новые документные RPC доступны в v1; v2 не
изменён. Дизайн, последовательность и corner cases — в
[контракте обработки](../product/grpc-document-cognify.md), результаты — в
[testing](../testing/README.md).

MCP `cognify` с inline `data` и HTTP `cognify` с `texts[]` сначала атомарно
создают серверный dataset/document source, source revision и SHA-256, затем
публикуют run. Переданный клиентом `document_id` не используется и удалён из
MCP descriptor. Ошибка подготовки source не оставляет run или частичные SQL
записи. Для нескольких `texts[]` terminal status сохраняется отдельно для
каждого документа; один data ID в двух datasets также имеет независимые
статусы по `dataset + document + collection`.

## Выдача и отзыв доступа

Получатель должен уже существовать в локальной базе пользователей. Email
SSO-пользователя сам по себе не гарантирует такую запись: см.
[корпоративный вход](../enterprise/enterprise-identity.md).

```sh
SHARE_ID=$(curl --fail-with-body -sS -X POST \
  -H "Authorization: Bearer $LEVARA_TOKEN" -H 'Content-Type: application/json' \
  --data '{"email":"colleague@example.org","role":"viewer"}' \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/shares" | jq -er '.id')
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/shares"
# Выполняйте отзыв после проверки доступа получателем:
curl --fail-with-body -sS -X DELETE -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/shares/$SHARE_ID"
```

Повторный grant обновляет роль и возвращает существующий ID. Отзыв
проверяет одновременно dataset ID и share ID. После него проверьте list,
raw download, sparse/vector search и RAG/MCP тем же токеном получателя.
Не передавайте пользователю ваш токен и не создавайте общую учётную запись.

Для одного уже зарегистрированного документа переведите policy в
`restricted`, затем выдайте grant по неизменяемому ID пользователя:

```sh
DOCUMENT_ID='document-id-from-dataset-data'
USER_ID='existing-user-id-in-the-same-tenant'

POLICY=$(curl --fail-with-body -sS \
  -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/policy")
ACL_REVISION=$(printf '%s' "$POLICY" | jq -er '.acl_revision')

POLICY=$(curl --fail-with-body -sS -X PATCH \
  -H "Authorization: Bearer $LEVARA_TOKEN" -H 'Content-Type: application/json' \
  --data "$(jq -n --argjson rev "$ACL_REVISION" \
    '{acl_revision:$rev,mode:"restricted"}')" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/policy")
ACL_REVISION=$(printf '%s' "$POLICY" | jq -er '.acl_revision')

POLICY=$(curl --fail-with-body -sS -X POST \
  -H "Authorization: Bearer $LEVARA_TOKEN" -H 'Content-Type: application/json' \
  --data "$(jq -n --argjson rev "$ACL_REVISION" --arg uid "$USER_ID" \
    '{acl_revision:$rev,principal_kind:"user",principal_id:$uid,role:"viewer"}')" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/grants")
ACL_REVISION=$(printf '%s' "$POLICY" | jq -er '.acl_revision')

curl --fail-with-body -sS -X DELETE \
  -H "Authorization: Bearer $LEVARA_TOKEN" -H 'Content-Type: application/json' \
  --data "$(jq -n --argjson rev "$ACL_REVISION" '{acl_revision:$rev}')" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/grants/user/$USER_ID"
```

Для группы создайте `POST /api/v1/document-groups` с `tenant_id` и `name`,
замените состав через `PUT /api/v1/document-groups/{groupId}/members` с
текущими `revision` и `members`, затем используйте `principal_kind:"group"`
и ID группы в том же grant-запросе. `GET .../recipients` возвращает только
активных пользователей и группы tenant этого документа; это document-scoped
список для менеджера, а не глобальный поиск каталога. `GET /documents/shared`
возвращает получателю его прямые и групповые document grants в active tenant.
Устаревшая revision возвращает 409, principal другого tenant — 403/400 без
изменения policy. Аудит различает успешные, отклонённые и неуспешные
register/mode/hold/grant/revoke/group mutations, сохраняет проверенные
actor/tenant и bounded document/principal IDs без содержимого документа.

## Оригинал и извлечённый текст

Для новых multipart-загрузок исходные байты и извлечённый UTF-8 текст
сохраняются отдельно. Название файла — отображаемая метка; физическое
хранилище использует owner/content identity и атомарную публикацию.
Разные документы с одинаковым именем не должны ссылаться на чужие байты.
ID документа следует оригиналу, даже когда два исходных файла дают один
и тот же текст. Повторная загрузка одинакового содержимого тем же owner
может повторно использовать запись; это не система версий документа.

```sh
# DOCUMENT_ID возьмите из списка data нужного набора.
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/raw?original=true" \
  -o downloaded-original
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/raw" \
  -o extracted-text.txt
```

По умолчанию `/raw` сохраняет совместимость и возвращает данные обработки.
Оба запроса проверяют права и связь документа с набором; ответ — opaque
binary с `nosniff`. Старые загрузки могли сохранить только извлечённый
текст и записать его путь также как original. Исправление не восстанавливает
утраченный исходный PDF: для точного оригинала его нужно загрузить снова.

`/raw/url` — отдельный механизм временных URL, по умолчанию 900 секунд,
максимум семь дней для поддерживающего presign backend. Для внутреннего
доступа с проверкой grant на каждом скачивании используйте `/raw`.

## Явная замена источника

`GET /datasets/{dataset}/data` возвращает для каждого документа
`source_revision` и `raw_content_hash`. Для замены одного физического источника
отправьте обычный multipart в `/add`, добавив точную пару CAS. `datasetId` и
точное `datasetName` обязательны; один запрос заменяет ровно один файл.

```sh
DOC=$(curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data" |
  jq -er --arg id "$DOCUMENT_ID" '.[] | select(.id == $id)')
SOURCE_REVISION=$(printf '%s' "$DOC" | jq -r '.source_revision')
RAW_CONTENT_HASH=$(printf '%s' "$DOC" | jq -r '.raw_content_hash')

curl --fail-with-body -sS -X POST \
  -H "Authorization: Bearer $LEVARA_TOKEN" \
  -F "datasetId=$DATASET_ID" -F "datasetName=$DATASET_NAME" \
  -F "replace_data_id=$DOCUMENT_ID" \
  -F "source_revision=$SOURCE_REVISION" \
  -F "raw_content_hash=$RAW_CONTENT_HASH" \
  -F 'data=@./new-version.pdf' \
  "$LEVARA_URL/api/v1/add"
```

Изменившая источник или structured JSON замена возвращает новый
`source_revision` и `raw_content_hash`; точный повтор с теми же байтами
идемпотентно сохраняет прежние revision и artifact ID. Устаревшая пара получает
409 и не меняет текущие байты. Замена повторно проверяет credential, право
записи, hold и document policy, повышает content revision при изменении и
сбрасывает прежнюю publication. Обычная загрузка не может обойти CAS для
зарегистрированного документа, даже если изменился только structured JSON.
Физический `data.id`, включённый более чем в
один dataset, сейчас не заменяется: сервер возвращает 409, чтобы изменение не
затронуло вторую ссылку неявно.

Если structured extractor вернул JSON, `structured_extractions` содержит
`artifact_id` и `artifact_path`. Значение `artifact_path` — URL API, а не путь
к файлу или ключ object storage. Скачать текущий артефакт можно теми же
credentials:

```sh
curl --fail-with-body -sS -H "Authorization: Bearer $LEVARA_TOKEN" \
  "$LEVARA_URL/api/v1/datasets/$DATASET_ID/data/$DOCUMENT_ID/structured-artifacts/$ARTIFACT_ID" \
  -o extraction.json
```

Сервер выдаёт только active artifact точной текущей `source_revision` и
`raw_content_hash`, повторно проверяет document ACL перед передачей, ограничивает
ответ 16 MiB и проверяет размер, SHA-256 и JSON. Поэтому прямой URL старой версии
перестаёт работать сразу после replacement. Доступ по индивидуальному или
групповому grant действует и для этого URL; отзыв grant или удаление участника
группы закрывает последующее чтение.

Structured artifact сохраняется тем же journaled ingest attempt, что и исходник
и projection. Ошибка object storage или SQL inventory откатывает публикацию и
очищает объекты попытки. В режиме без БД extraction остаётся в ответе `/add`, но
управляемый artifact и URL не создаются, потому что их нельзя связать с ACL и
версией источника. Изменение JSON при той же текстовой projection входит в тот
же source/content version domain: два writer с одной CAS-парой не могут оба
опубликовать разные artifacts. Одинаковые документы в одном batch используют
одни object paths и одну inventory-запись.

## Качество обработки и ошибки

| Материал | Путь обработки | Что проверять |
|---|---|---|
| TXT, Markdown, CSV, JSON, XML, YAML, log | UTF-8 текст | Кириллица, переносы, числовые значения; NUL/невалидный UTF-8 отклоняются |
| PDF с текстовым слоем | Парсер документов | Порядок колонок, страницы, таблицы, заголовки; наличие текста не гарантирует верную структуру |
| PDF-скан | Нет гарантированного OCR fallback в обычном Extract | Пустой результат — 422; отдельно подтвердите настроенный OCR/structured pipeline |
| DOCX, PPTX, XLSX, HTML, EPUB, ODT | Парсер формата | Текст, ячейки/слайды/порядок, отсутствие служебного XML в поиске |
| Изображение | Настроенный OCR/vision backend | Реальная читаемость, язык, поворот, мелкий шрифт; успешный HTTP не измеряет точность |
| Аудио | `WHISPER_ENDPOINT`, при необходимости key/model | Транскрипт, язык, тишина, длительность и ошибка backend |
| Табличное структурированное извлечение | schema + настроенный structured endpoint | JSON, единицы, типы/пропуски, projection и сохранение artifact |

Multipart сначала читает и локально проверяет весь batch. Локально неверный
второй файл не отправляет первый во внешний structured extractor и не создаёт
SQL/storage/artifact записи. Перед первым внешним вызовом сервер повторно
проверяет credential и право записи, удерживая bounded authorization fence до
завершения вызовов. Timeout или частичный отказ extractor возвращает 422 без
публикации batch; retry начинает новую попытку. Ошибка чтения возвращает 400,
ошибка SQL/хранилища — 500. JSON требует непустое поле `data`. Ошибки URL fetch
не превращают URL в якобы извлечённый документ.

SQL-записи dataset/data/link/artifact фиксируются одной транзакцией. В
авторизованной DB-backed загрузке неудача Save или SQL очищает все объекты
попытки; незавершённый процесс оставляет `ingest_pending_uploads` для offline
recovery. Не удаляйте journaled blobs вручную без проверки SQL-ссылок и
резервной копии.

Для оценки качества возьмите размеченный набор своих документов: точные
контрольные строки и числа, таблицы с ожидаемыми ячейками, OCR-транскрипты,
вопросы с эталонными ответами и отрицательные вопросы. Измеряйте долю
успешного извлечения, полноту фактов, OCR CER/WER, retrieval recall@k,
правильность цитат, время и размер по каждому формату. Локальные
детерминированные проверки не являются замером качества на вашем корпусе.

## Удаление и повторная обработка

DELETE `/datasets/{dataset}/data/{document}` удаляет связь с выбранным
набором; общий документ и его active structured artifact остаются, пока есть
другая связь. После удаления последней связи structured artifact сначала
становится недоступным в SQL, затем удаляется из настроенного storage. Если
storage временно недоступен, ответ содержит `artifact_cleanup_pending: true`:
retired-запись сохраняется, а повторная cleanup безопасна. Hold блокирует
replacement/delete/prune до изменения inventory или storage.
Поле `artifact_cleanup_pending` также возвращают upload/replacement и rename,
если retired artifact не удалось физически удалить.

REST `/graph/path` проверяет source assertions каждого ребра и обоих endpoints
до выбора маршрута; недоступная короткая связь не скрывает разрешённый длинный
маршрут. Документ и его publication должны оставаться разрешёнными в том же SQL
snapshot до закрытия ответа. Request/credential deadline запрещает следующее
чтение response stream даже при задержке callback таймера; это не обещание
атомарного завершения сетевой отправки на границе deadline. В path API
`as_of=0` сохраняет все временные связи, положительный `as_of` включает конец
интервала; current/as_of `query_entity` имеет отдельный temporal контракт.
Authenticated Neo4j path без SQL authority возвращает503.

Local offline SQLite backup сохраняет held policy, tenant, source lineage и
raw/original/structured bytes независимо от живых каталогов. Снятие hold и
удаление живой association не изменяет прежний архив: его восстановленная
policy по-прежнему блокирует delete. Это проверка локального held restore;
внешний legal hold, S3 Object Lock и сроки retention требуют отдельной приёмки.

Это не обещание физического стирания всех производных: raw blobs, старые
индексы, граф и резервные копии требуют отдельной процедуры очистки и retention.

После удаления проверьте прямое чтение и поиск, включая старые коллекции.
Исторические фрагменты без `document_id` нельзя однозначно связать с одним
файлом: для них нужна контролируемая перестройка соответствующего индекса.
Не используйте массовый `prune` как замену удалению одного документа.

Проверенные сценарии, незакрытые ограничения и приоритеты развития собраны
в [матрице приёмки](../testing/document-workflow-scenarios.md).

## Temporal graph precision and enrichment availability

`query_entity` uses current lower/upper validity bounds or an RFC3339 `as_of` snapshot with half-open intervals `[valid_from,valid_until)`. Omitted/empty `as_of` retains current mode; malformed or non-string values reject before SQL. Both SQL dialects use supported microsecond instants: new episode timestamps are normalized before binding; SQLite candidate strings are parsed precisely with PostgreSQL-compatible fractional ties-to-even. SQLite malformed persisted bounds are hidden and do not stop paging. Raw historical arbitrary native nanos imports are not repaired. Public graph/path retains its separate documented integer-second, AsOf0/all and inclusive-end contract.

Returning an exclusive relationship to an earlier target creates a new temporal episode. Closed history stays closed; retry of the current relationship reuses its ID and original start. Sorted source/node SQL locks serialize transitions and capture their shared boundary after lock acquisition. A missing source in an exclusive edge-only batch rejects and rolls back. No automatic recovery of already lost historical transitions or Neo4j parity is implied.

`POST /memify`, its status and stream routes currently return503 in authenticated mode (or for a caller with a user identity). The existing maintenance implementation cannot provide source-aware asynchronous authorization. Trusted anonymous local mode remains available; local entity consolidation preserves primary source metadata/dataset, and redundant graph snapshot replay is removed. These are explicit availability limits; administrator admission alone is not asynchronous source authorization. Source-aware authenticated enrichment remains unavailable; verified native SQL community rebuilding is documented below.


## Global community response authority

Authenticated `list_communities` requires an active instance administrator, read permission, and no selected tenant. Request arguments cannot supply broader actor authority. The SQL result is fully materialized and rows are closed before response authorization is reacquired, including with a one-connection pool. Trusted anonymous local empty/filter/error result shapes remain compatible.

Completed protected responses use the earlier request deadline or verified JWT/external expiry. SQL acquisition and construction remain cancelable; only the completed body observer detaches from handler cancellation. The transfer fence retains credential/admin/source authority until the actual response Close, including after observer expiry; subsequent reads fail after expiry and repeated Close releases once. This bounded lifetime does not claim an arbitrary blocked transport can be forcibly drained or that earlier provider work is automatically credential capped.

Community replacement checks every SQL operation and rolls back on failure on SQLite and PostgreSQL. Legacy summaries retain their text with empty generation, empty proof, and unverified lineage. Verified rebuilding now materializes one immutable native SQL graph snapshot, including all detection nodes, active edges and both endpoints. All communities carry the complete used native source closure and canonical snapshot digest; parent summaries use only materialized children. Known invalid/retired/revised sources fail before model effects. Legacy or unsupported proof is never automatically verified. Proof is bounded to 256 dependencies, depth16 and 128 KiB; native lineage accepts the existing serializer's empty workspace fields but rejects nonempty workspace evidence.

Communities, memberships, summaries, generation and proof publish in one checked transaction. The source fence and PostgreSQL nodes-before-edges graph locks remain held until started model calls actually return. Pruning uses the same graph lock order. The supported verified path uses full Louvain recomputation; incremental optimization is deferred. Legacy summary updates clear their verification/generation/proof. Missing model yields no invented summary, while preserving source proof where valid.

Embedding starts only after commit and explicit SQL fence release, including configured embedding guards on one connection. Embedding failure preserves committed SQL publication; late canceled vectors are not inserted. Physical stale vectors can remain: consumers require matching SQL generation and use SQL summary text, validate all native/raw dependencies, and recheck exact materialized publication before model/response transfer. Generic search carries trusted server collection origin, so malformed summary records cannot bypass proof by omitting a metadata marker. SQL/vector effects are not atomic, and graph snapshot proof does not schedule automatic rebuilding when an edge later expires. Source-scoped community partitions and Neo4j parity are outside this native global-publication change.
