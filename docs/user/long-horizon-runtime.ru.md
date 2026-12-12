# Long-Horizon Task Runtime

[English version](long-horizon-runtime.md)

Long-Horizon Task Runtime — включаемый отдельно журнал исполнения Levara для работы, которая
должна переживать сжатие контекста, перезапуски процесса, передачу между
агентами и продолжение по расписанию. В SQL сохраняются цель, полномочия,
Definition of Done, версионированный план, атомарные leases шагов, неизменяемые
evidence, checkpoints, blockers и состояние завершения.

Работу выполняет внешний агент/host или ограниченный server worker, описанный
ниже. Журнал не выдаёт дополнительных полномочий; он делает состояние и
доказательства восстанавливаемыми и детерминированно проверяет завершение.

## Включение

Task-инструменты требуют SQL-базу, `LEVARA_LONG_HORIZON_RUNTIME=1` и toolset
`long-horizon` либо `full`. Настройте их перед запуском сервера:

```bash
export DB_PROVIDER=sqlite
export DB_PATH=./data/levara.db
export LEVARA_LONG_HORIZON_RUNTIME=1
export LEVARA_MCP_TOOLSET=long-horizon
./levara-server -profile=standalone -host=127.0.0.1 -port=8080 -grpc-port=0
```

Профиль `full` также включает Task Runtime, пока активен feature flag. После
изменения переменных перезапустите сервер и переподключите MCP-клиент, чтобы он
обновил `tools/list`.

Поддерживаются SQLite и PostgreSQL, но Task Runtime не работает в WAL-only
конфигурации с отключённой SQL-базой. Для artifact receipts дополнительно нужен
настроенный локальный storage/workspace root или object-storage backend.

Проверка runtime:

- `runtime_stats` сообщает `task_runtime.enabled=true`;
- `doctor` видит схему Task Runtime и не находит orphan-записей;
- в списке MCP присутствуют восемь `task_*` инструментов.

## Ограниченный workspace worker

С SQL-конфигурацией выше включите исполнение на сервере:

```bash
export LEVARA_LONG_HORIZON_RUNTIME=1
export LEVARA_TASK_WORKER=1
export LEVARA_MCP_TOOLSET=full
```

Сервер подключает [NewTaskExecutor](../../internal/http/task_executor.go), который
поддерживает только `workspace_read` и `workspace_write`; у write поле `index`
должно отсутствовать либо быть false. Shell, network, indexing и неизвестные
аргументы отклоняются. В `long-horizon` есть `task_step`, но нет workspace action
tools; в `workspace` нет `task_step`. Execution fence требует оба инструмента,
поэтому для этого worker задайте явный `full` и проверяйте фактический `tools/list`.

Исполняемый шаг требует `action` (`kind=mcp_tool`, имя инструмента, аргументы
и output assertions) и `criterion_ids`. В authority задачи нужны `auto_run=true`,
`allowed_tools` и digest-pinned [authority-манифест](../developer/authority-manifests.md),
который разрешает инструмент и существующий canonical directory. Дополнительно
нужны authenticated owner задачи, действующий lease и workspace grant.
DevMode отклоняется. Descriptor-based filesystem confinement поддерживает Linux
и macOS; остальные платформы отклоняют эти файловые действия. Работу за пределами
этого ограниченного набора выполняет внешний host в пределах его полномочий.

## Жизненный цикл

```mermaid
flowchart LR
  Open["task_open<br/>цель + DoD"] --> Plan["task_plan<br/>шаги + зависимости"]
  Plan --> Claim["task_step: claim"]
  Claim --> Work["выполнить один шаг"]
  Work --> Evidence["task_receipt"]
  Evidence --> Checkpoint["task_checkpoint"]
  Checkpoint --> Pass["task_step: pass/fail/release"]
  Pass --> Bootstrap["task_bootstrap"]
  Bootstrap --> Claim
  Pass --> Validate["task_validate"]
  Validate --> Complete["task_complete"]
```

| Инструмент | Ответственность |
|---|---|
| `task_open` | Создать или идемпотентно открыть задачу в одной collection и room |
| `task_plan` | Сохранить ациклический план шагов до начала исполнения |
| `task_bootstrap` | Восстановить ограниченное состояние, следующий шаг, blockers и scoped memory |
| `task_step` | Атомарно claim/renew/release/pass/fail lease одного шага |
| `task_receipt` | Добавить неизменяемое command/artifact/source/observation/reviewer evidence |
| `task_checkpoint` | Сохранить recovery-сводку, добавить/разрешить blockers и предложить память |
| `task_validate` | Найти отсутствующие, устаревшие или неуспешные evidence и незавершённое состояние |
| `task_complete` | Завершить валидную задачу и продвинуть принятые memory candidates |

## Минимальный рабочий процесс

Ниже показаны аргументы MCP-инструментов, а не сырые HTTP-запросы. Для каждой
следующей мутации используйте последний возвращённый `version` как
`base_version` или `expected_version`.

### 1. Открыть scoped task

```json
{
  "collection": "levara",
  "room": "task-runtime",
  "objective": "Опубликовать Long-Horizon Runtime с проверенной документацией",
  "idempotency_key": "publish-v1",
  "risk_level": "medium",
  "authority": {
    "may_edit_repository": true,
    "may_publish_branch": true,
    "may_deploy": false
  },
  "definition_of_done": [
    {
      "criterion_id": "tests",
      "description": "Релевантные Go-тесты проходят",
      "required": true
    },
    {
      "criterion_id": "docs",
      "description": "Английское и русское руководства описывают поставляемое поведение",
      "required": true
    }
  ]
}
```

Сохраните возвращённый `task_id`: это стабильный recovery handle. Повторный
вызов с тем же owner, collection и `idempotency_key` вернёт существующую задачу.

### 2. Составить проверяемый план

```json
{
  "task_id": "<task-id>",
  "base_version": 2,
  "steps": [
    {
      "step_id": "implement",
      "description": "Реализовать и протестировать runtime",
      "criterion_ids": ["tests"]
    },
    {
      "step_id": "document",
      "description": "Описать запуск, жизненный цикл и ограничения",
      "dependencies": ["implement"],
      "criterion_ids": ["docs"]
    }
  ]
}
```

Зависимости должны ссылаться на шаги той же задачи и образовывать ациклический
граф. После запуска любого шага заменить план нельзя.

### 3. Захватить один шаг

Непосредственно перед claim вызовите `task_bootstrap`, затем захватите
возвращённый доступный шаг:

```json
{
  "task_id": "<task-id>",
  "step_id": "implement",
  "action": "claim",
  "base_version": 3,
  "actor_id": "agent:implementer",
  "lease_seconds": 900
}
```

Lease ограничивается диапазоном 30–3600 секунд. Только владелец lease может
выполнить renew, release, pass или fail. Истёкший lease может перехватить другой
actor.

### 4. Приложить наблюдаемое evidence

```json
{
  "task_id": "<task-id>",
  "base_version": 4,
  "idempotency_key": "go-test-pkg-mcp-1",
  "receipt_type": "command",
  "status": "pass",
  "criterion_ids": ["tests"],
  "observation": "go test ./pkg/mcp завершился успешно",
  "exit_code": 0,
  "workspace_revision": "<actual-workspace-revision>"
}
```

Повторный idempotency key для receipt или checkpoint требует того же нормализованного запроса: evidence, проверенного владельца, effective actor и побочных эффектов checkpoint. Точный повтор допускает старый base version и возвращает прежний ID и актуальную version. Изменённый payload возвращает явный конфликт без изменения ledger. Порядок ключей объекта и игнорируемые поля не меняют идентичность; порядок применяемых массивов сохраняется.

Исторические receipts/checkpoints без сохранённого digest запроса остаются читаемыми и пригодными как evidence, но повтор такого ключа возвращает явную ошибку unverifiable payload. Additive migration не угадывает исходный запрос и не повторяет эффекты checkpoint. Новый ключ используйте только для намеренно новой операции.

Receipts неизменяемы и идемпотентны. Фиксируйте реально наблюдаемый результат:
намерение или summary не является evidence. Для `command`, `artifact` и
`reviewer` обязателен workspace revision. После изменения revision старое
evidence отмечается как stale.

Artifact receipt требует `evidence_uri` и полный SHA-256 digest. Поддерживаются
`file://` внутри настроенных storage/workspace roots и `storage://` из
настроенного backend. При completion runtime повторно читает байты и проверяет
digest.

Completion проверяет authoritative SQL внутри ограниченной write transaction. Для workspace artifacts native project lock удерживается до commit или rollback: совместимые workspace writers не могут заменить проверенные байты в этом интервале. Отмена и expiry credential освобождают guards без завершения задачи. Повтор completed-задачи тоже требует актуального write-доступа. Произвольная запись через ОС или object backend не соблюдает workspace lock; атомарность filesystem/SQL при power loss не заявляется.

### 5. Checkpoint, blocker и продолжение

Checkpoint хранит компактное проверенное recovery-состояние:

```json
{
  "task_id": "<task-id>",
  "base_version": 5,
  "idempotency_key": "checkpoint-after-tests",
  "step_id": "implement",
  "summary": "Реализация и сфокусированные тесты завершены",
  "verified": ["tests"],
  "next_action": "Обновить эксплуатационную документацию",
  "workspace_revision": "<actual-workspace-revision>"
}
```

Если требуется внешнее полномочие или решение, добавьте blocker. После
выполнения условия создайте новый checkpoint с точными активными ID из
`task_bootstrap`:

```json
{
  "task_id": "<task-id>",
  "base_version": 6,
  "idempotency_key": "publication-approved",
  "summary": "Владелец репозитория разрешил публикацию ветки",
  "resolved_blocker_ids": ["<blocker-id>"]
}
```

Разрешение blocker сохраняет его историю и записывает `resolved_at`, но не
расширяет сохранённые полномочия задачи.

### 6. Валидация и завершение

После прохождения обязательных шагов и освобождения leases вызовите
`task_validate` с `mode=completion`. Завершение отклоняется, пока остаётся хотя
бы одно условие:

- обязательный критерий не имеет passing receipt;
- evidence устарело или имеет статус fail;
- обязательный шаг не завершён;
- активен blocker или lease;
- high-risk task не имеет актуального passing `reviewer` receipt.

Вызывайте `task_complete` только с версией из последнего bootstrap или
validation. Принятые memory candidates сохраняются с provenance задачи и
receipts; неподдерживаемые или недостаточно доказанные кандидаты отклоняются.

## Правила восстановления и конкурентности

- Используйте `task_id` как recovery handle; не восстанавливайте операционное
  состояние из истории чата.
- Вызывайте `task_bootstrap` после restart, handoff, compaction, version
  conflict или истёкшего lease. Бюджет — 100–4000 приблизительных токенов.
- Каждая мутация увеличивает optimistic version. При конфликте снова выполните
  bootstrap и примите решение по актуальному состоянию.
- Используйте стабильный idempotency key для open, receipt и checkpoint.
- Один actor должен выполнять один claimed step за раз. Проверка зависимостей и
  claim lease атомарны.

## Безопасность и ограничения

Task Runtime хранит состояние и доказательства в SQL. Read-only WebUI `/tasks`
показывает задачи, шаги, lease, receipts, checkpoints и blockers. Работу выполняет
внешний агент/host или ограниченный worker; журнал не выдаёт новые права.

- Профиль инструментов управляет видимостью, но не заменяет авторизацию.
- Scope задачи включает владельца, collection и room.
- Artifact verification проверяет поддерживаемые источники и containment путей;
  неизвестные URI не становятся доверенными автоматически.
- Ограниченный executor записывает observation receipt по фактическому output
  инструмента и проверяет output assertions шага; passing workspace action
  не доказывает запуск shell-команды или отдельной проверки качества.
  `NewLoggingStepExecutor` остаётся compatibility fallback и отклоняет исполнение;
  сервер использует `NewTaskExecutor`.
- [Authority-манифест](../developer/authority-manifests.md) привязан к задаче; digest проверяется
  на HTTP claim и повторно в ограниченном workspace executor. Executor проверяет
  tool и directory grants для поддерживаемых действий; manifest helpers
  не образуют универсальный sandbox для всех production-действий.

Схемы — [API contract](../api-contract.md), реальные границы тестового evidence —
[testing](../testing/README.md). [English version](long-horizon-runtime.md) описывает тот же
runtime; maturity-ярлык не заменяет проверку вашего executor и хранилища.
