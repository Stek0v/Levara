<p align="center">
  <img src="./assets/readme/hero-ru.svg" width="100%" alt="Levara даёт AI-агентам постоянный структурированный контекст через карту памяти room × hall">
</p>

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26.12-00ADD8?logo=go&logoColor=white" alt="Go 1.26.12 или новее"></a>
  <a href="./docs/api-contract.md"><img src="https://img.shields.io/badge/MCP-native-2658D8" alt="Нативная поддержка Model Context Protocol"></a>
  <a href="./docs/operations/profile-presets.md"><img src="https://img.shields.io/badge/profiles-personal%20%E2%86%92%20enterprise-17202A" alt="Профили исполнения от Personal до Enterprise"></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-MIT-28835E" alt="Лицензия MIT"></a>
</p>

<p align="center">
  <a href="./README.md">English</a> ·
  <a href="#быстрый-старт">Быстрый старт</a> ·
  <a href="#карта-возможностей">Возможности</a> ·
  <a href="#как-это-работает">Архитектура</a> ·
  <a href="#эксплуатация-и-webui">Эксплуатация</a> ·
  <a href="./docs/README.ru.md">Документация</a> ·
  <a href="./docs/api-contract.md">Контракт API</a>
</p>

Levara помогает ИИ-помощнику продолжить работу в новом чате. Спросите,
почему команда изменила срок возврата товара. Помощник может найти решение
в памяти проекта, а действующий срок проверить в документе. Вы выбираете,
к каким данным ему разрешён доступ.

## Зачем нужна Levara

| Хочу | С чего начать |
|---|---|
| **Понять, что запоминает помощник** | [Один вопрос и три источника](docs/user/explainer.md#один-вопрос-и-три-разных-источника) |
| **Попробовать с подключённым помощником** | [Два готовых запроса без терминала](docs/user/explainer.md#память-в-двух-чатах) · [Найти свой документ](docs/user/explainer.md#поиск-в-интерфейсе) |
| **Подключить и настроить** | [Локальный запуск](#быстрый-старт) · [Шпаргалка специалиста](docs/user/explainer.md#шпаргалка-специалиста) |
| **Внедрить в компании** | [От Personal до Enterprise](docs/user/explainer.md#от-личного-сервера-до-компании) · [Проверить права](docs/testing/document-workflow-scenarios.md) |

[Семь режимов поиска](docs/user/explainer.md#семь-режимов-поиска) · [Помощь при ошибках](docs/user/explainer.md#если-что-то-пошло-не-так) · [Схемы работы](docs/user/operating-modes.ru.md) · [Все инструкции и офлайн-версия](docs/README.ru.md)

## Быстрый старт

Если помощник уже подключён, сразу [проверьте память в новом чате](docs/user/explainer.md#память-в-двух-чатах).
Для установки на свой компьютер нужны Git, Make и версия Go из [go.mod](go.mod).
Команды рассчитаны на новую локальную базу SQLite и свободный порт 8080.
В готовой копии v3 пропустите клонирование.

```bash
git clone --branch codex/v3-webui-audit https://github.com/Stek0v/Levara.git && cd Levara
make build
LEVARA_PROFILE=personal LEVARA_MCP_TOOLSET=core DB_PROVIDER=sqlite DB_PATH="$PWD/data/levara.db" \
./levara-server -profile=standalone -host=127.0.0.1 -port=8080 \
  -grpc-port=0 -dim=768 -data-dir="$PWD/data"
```

Если клиент принимает настройки MCP в формате JSON, добавьте в них сервер.

```json
{
  "mcpServers": {
    "levara": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

Для других форматов клиента, включая Codex, откройте [настройку подключения, EN](docs/tutorials/02-agent-integration.md).
Обновите список инструментов и [проверьте сохранение и чтение](docs/user/explainer.md#память-в-двух-чатах).
Для этого достаточно SQLite. [Проверка после перезапуска](docs/tutorials/00-getting-started-ru.md)
использует тот же файл базы.

Для поиска по смыслу подключите совместимый сервис, задайте `EMBEDDING_ENDPOINT`,
`EMBEDDING_MODEL` и перезапустите с `-profile=standalone-embed` и фактическим
`-dim`. В примере взято 768 для [учебной модели](docs/user/getting-started.md#add-semantic-document-search).
Новые документы нужно обработать. Для PRECISE дополнительно нужен
[MiniLM](deploy/rerank/README.md). Примеры клиентов есть в [examples/agent-hosts](examples/agent-hosts).

Проверьте, что объявляет ваш сервер:

```bash
curl -fsS http://127.0.0.1:8080/api/v1/admin/mcp/summary | jq '{toolset, advertised_tools}'
# {"toolset":"core","advertised_tools":13}
```

> [!IMPORTANT]
> В режиме Personal аутентификация по умолчанию не требуется. Оставляйте
> listener на loopback или включите аутентификацию, прежде чем
> открывать доступ другим машинам.

### Docker

Перед запуском Compose задайте публикацию портов на loopback либо включите
аутентификацию для сетевого доступа. В базовом compose-файле порты публикуются
на всех интерфейсах хоста, а auth по умолчанию выключена. Используйте
[рецепт Docker](docs/operations/deployment.md#docker) с явными настройками.

Production-подобные примеры конфигурации Personal, Solo Pro, Team и Enterprise
смотрите в [docs/operations/profile-presets.md](docs/operations/profile-presets.md).

## Проверки и качество

[Проверки от 12 декабря 2026 года](docs/testing/README.md#проверка-режимов-levara)
охватывают режимы MCP, сохранение памяти, синхронизацию и запуск с PostgreSQL.
[Сравнение PRECISE](docs/testing/README.md#точный-поиск-на-русских-запросах)
показывает позиции прямых ответов и задержки на одном архиве.

## Карта возможностей

Полный список возможностей, продуктовых поверхностей и групп MCP-инструментов —
в [docs/architecture/capability-map.md](docs/architecture/capability-map.md). Сгенерированный каталог
API — [docs/api-contract.md](docs/api-contract.md); bootstrap-маршруты
идентичности описаны в [API guide](docs/developer/api-reference.md).

## Документы и совместная работа

Загрузите документ через WebUI или CLI, проверьте извлечение текста и
индексацию, затем сверьте ответ с источником. Полный процесс описан в
[управлении документами](docs/user/document-management.md), а ошибки, повторная
обработка и проверки доступа — в [приёмочных сценариях](docs/testing/document-workflow-scenarios.md).

В панели доступа можно дать пользователю или группе организации роль
`viewer`, `editor` или `admin` для одного документа. Проверьте доступ к этому
файлу, отказ при чтении соседнего и результат после отзыва. Роли на весь набор
назначаются отдельно. [Настройка команды](docs/enterprise/team-onboarding.md).

## Как это работает

```mermaid
flowchart TD
  A["Агент через MCP"] --> P["Проверка прав на действие и данные"]
  U["WebUI и CLI через REST"] --> P
  G["Документы через gRPC v1"] --> P
  P --> M["Память и задачи"]
  P --> W["Рабочие файлы"]
  P --> D["Обработка документов"]
  P --> S["Поиск"]
  M --> SQL[("SQLite или PostgreSQL")]
  W --> MD[("Markdown")]
  D --> O[("Оригиналы и извлечённый текст")]
  D --> I["Векторный индекс, BM25, граф"]
  S --> I
  S -.-> R["MiniLM для PRECISE"]
  S -.-> L["LLM для генерации ответа"]
```

Levara отделяет авторитетные записи от производных индексов:

- SQL хранит память, метаданные графа, задачи, receipts, идентификацию и
  эксплуатационное состояние.
- Markdown хранит человекочитаемый источник истины workspace.
- HNSW, BM25 и проекции графа ускоряют поиск и могут быть перестроены.
- Политика доступа находится над операциями памяти/workspace в MCP и REST.
- Контракты аудита и адаптеров остаются вне ядра поиска.

## Профили MCP-инструментов

`LEVARA_MCP_TOOLSET` уменьшает стоимость схем инструментов, открывая только
нужную агенту поверхность:

| Профиль инструментов | Назначение |
|---|---|
| `core` | Выбор контекста, wake-up, recall/save памяти, поиск и doctor |
| `memory` | Полный жизненный цикл памяти, консолидация, diaries и feedback |
| `workspace` | Базовая память и безопасный авторинг Markdown workspace |
| `ops` | Здоровье, ошибки, reconciliation, sync, аудит и индексация |
| `long-horizon` | Изолированная память, задачи, receipts, валидация и завершение |
| `full` | Обратно совместимый канонический каталог |

При `LEVARA_PROFILE=personal` без явного `LEVARA_MCP_TOOLSET` сервер объявляет
`core`; эффективное имя и источник видны в `/api/v1/admin/mcp/summary` и в стартовом
логе. `light` остаётся устаревшим псевдонимом `memory`. Профили инструментов не
являются границами авторизации; проверки JWT/API key и workspace policy
применяются независимо.

[Task Runtime](docs/user/long-horizon-runtime.ru.md) хранит план и подтверждения
в SQL. Для MCP нужны `LEVARA_LONG_HORIZON_RUNTIME=1` и набор `long-horizon` или
`full`. WebUI показывает задачи в режиме чтения. Встроенный исполнитель требует
`full`, `LEVARA_TASK_WORKER=1` и явных полномочий. Он умеет читать и записывать
Markdown без индексации. Остальные действия выполняет внешний агент.

## Профили исполнения

Levara использует три разных переключателя профилей:

| Переключатель | Значения | Назначение |
|---|---|---|
| `LEVARA_PROFILE` | `personal`, `solo_pro`, `team`, `enterprise` | Продуктовая и governance-модель |
| `-profile` | `standalone`, `standalone-embed`, `full` | Функциональный bootstrap сервера |
| `LEVARA_MCP_TOOLSET` | `core`, `memory`, `workspace`, `ops`, `long-horizon`, `full` | MCP-схема, доступная агентам |

Один сервер поддерживает четыре сценария развёртывания. Примеры ниже требуют настройки соответствующих служб.

| Продуктовый профиль | Пример конфигурации | Что добавляет |
|---|---|---|
| **Personal** | SQLite, локальные файлы, локальный MCP, auth опционально | Долговременная память и workspace одного разработчика |
| **Solo Pro** | SQLite или PostgreSQL, sync, backups, опциональное S3-совместимое хранилище | Несколько устройств или связка Mac/Pi |
| **Team** | PostgreSQL, обязательный auth, общий workspace, отдельные credentials агентов | Project sharing, ACL, аудит и async jobs |
| **Enterprise** | PostgreSQL, tenant enforcement, центральные границы identity/audit | Governance и интеграция через адаптеры |

`LEVARA_PROFILE_STRICT=1` проверяет обязательную конфигурацию Team/Enterprise
до открытия listener. Она не проверяет доступность IdP или всю защиту окружения.

## Интерфейсы

| Поверхность | По умолчанию | Текущий контракт | Для чего |
|---|---:|---:|---|
| MCP Streamable HTTP (latest) | `/mcp/2026-07-28` | stateless, metadata в каждом запросе | современные MCP-клиенты |
| MCP Streamable HTTP (legacy) | `/mcp` | [Каталог инструментов](docs/api-contract.md) | AI-агенты и интеграции IDE |
| REST | `:8080` | [Каталог маршрутов](docs/api-contract.md) | WebUI, приложения и эксплуатация |
| gRPC v1/v2 | `:50051` | Хранилище и операции с документами | Глобальные операции требуют администратора при включённой авторизации. Для загрузки и обработки документов в v1 действуют JWT и права на источник |
| CLI | Локальные бинарники | server, client, backup, contract и host tooling | Операторы и автоматизация |
| WebUI | `:3000` в разработке | Приложение Next.js | Пользователи, операторы и reviewers |

Настройка адресов, SQL и моделей описана в [руководстве по развёртыванию](docs/operations/deployment.md).

## Эксплуатация и WebUI

WebUI — реальная эксплуатационная поверхность над backend, а не отдельное
хранилище данных:

| Процесс | Экраны |
|---|---|
| Знания | Datasets, collections, Cognify, поиск, чат и исследование графа |
| Память | Memories, поведение памяти и scaffold proposals |
| Workspace | Manifest, artifacts, поиск, авторинг, indexing jobs и аудит |
| Эксплуатация | Dashboard, sync, analytics, administration и settings |

Эксплуатационные API и MCP-инструменты открывают:

- здоровье зависимостей, runtime-конфигурацию и статистику коллекций;
- активные/недавние ingestion runs, зарегистрированные ошибки и heartbeat;
- SQL↔vector reconciliation памяти и повтор неудачных index jobs;
- watch-состояние workspace, конфликты, журнал аудита, задачи индексации и
  переиндексации;
- sync-манифесты, состояние push/pull и опциональный перенос коллекций;
- метрики Prometheus, экспорт аудита JSONL, backup/restore и runbooks
  watchdog для macOS.

Настройку, мониторинг, заметки по безопасности, Playwright-проверки и рабочие
процессы смотрите в
[docs/operations/webui-operations.md](docs/operations/webui-operations.md).

## Безопасность и enterprise-границы

Доступны JWT/API-ключи, индивидуальные права на датасет, проверки доступа
к workspace и tenant membership, строгая проверка запуска и экспорт аудита.
`room` и `hall` упорядочивают память; они не назначают и не ограничивают права.

[Корпоративный вход](docs/enterprise/enterprise-identity.md) поддерживает LDAP/AD,
браузерный OIDC, проверку OIDC-токенов и SAML. SCIM управляет пользователями
и группами. Для пилота проверьте членство, доступ и отзыв на своём каталоге.

Для [объектов и аудита](docs/enterprise/enterprise-storage-audit.md) реализованы S3,
AWS KMS и очередь доставки событий MCP и workspace во внешний приёмник.
Проверяйте восстановление, смену ключей и доставку на реальных системах.
Полное юридическое удержание данных пока не обеспечено. Для локальной
обработки проверьте также адреса моделей, извлечения текста и синхронизации.

## Разработка

```bash
# Узкий gate для каждого commit
git diff --check
make test-commit

# Gates профилей и публичного контракта
make profile-config-check
make contract-check

# Расширенный локальный gate релиз-кандидата
make test-release-candidate
```

Полезные документы:

| Документ | Назначение |
|---|---|
| [docs/api-contract.md](docs/api-contract.md) | Сгенерированный инвентарь REST, gRPC, MCP и схем |
| [docs/testing/README.md](docs/testing/README.md) | Результаты, воспроизведение и ограничения проверок |
| [docs/operations/profile-presets.md](docs/operations/profile-presets.md) | Рабочие примеры продуктовых профилей |
| [docs/architecture/product-ladder.md](docs/architecture/product-ladder.md) | Источник истины возможностей и enterprise-границ |
| [docs/operations/webui-operations.md](docs/operations/webui-operations.md) | Настройка WebUI, мониторинг и процессы |
| [docs/user/memory-workflow-skill.ru.md](docs/user/memory-workflow-skill.ru.md) | Установка и использование skill автоматической памяти Levara |
| [docs/user/long-horizon-runtime.ru.md](docs/user/long-horizon-runtime.ru.md) | Настройка Task Runtime, жизненный цикл, evidence и восстановление |

## Участие в разработке

Прочитайте [CONTRIBUTING.md](CONTRIBUTING.md), явно фиксируйте изменения
публичного контракта и запускайте соответствующие gates перед pull request.
Заявления о профилях должны соответствовать product ladder, а изменения
MCP/REST/gRPC — регенерировать и проверять канонический контракт.

## Лицензия

MIT. См. [LICENSE](LICENSE).
