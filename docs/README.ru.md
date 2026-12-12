# Документация Levara

[English](README.md) · [О проекте](../README_RU.md) · [Помощь при ошибках](user/explainer.md#если-что-то-пошло-не-так) · [Чтение без сети](#чтение-без-сети)

Если у вас уже есть помощник с Levara, [откройте два чата](user/explainer.md#память-в-двух-чатах). По ID записи вы проверите, что помощник нашёл сохранённое решение. Установка для этого не нужна.

## Хочу понять

- [Levara простыми словами](user/explainer.md) — что переживёт смену чата и [когда достаточно разового чтения](user/explainer.md#один-вопрос-и-три-разных-источника).
- [Семь режимов на одном вопросе](user/explainer.md#семь-режимов-поиска) — когда искать по словам, по смыслу или просить готовый ответ.
- [Схемы работы](user/operating-modes.ru.md) — где хранятся данные и что означают результаты.

## Хочу пользоваться

- [Загрузить и найти файл](user/explainer.md#поиск-в-интерфейсе) → [проверить версию или поделиться с коллегой](user/document-management.md).
- [Поручить помощнику отбор источников](user/memory-workflow-skill.ru.md) → [проверить действия по примерам](user/features-guide.md).
- [Работать с файлами Markdown](developer/markdown-native-workspace.md) → [подключить выбранные файлы](developer/recipes/markdown-files-to-brain.md).
- [Продолжить длительную задачу](user/long-horizon-runtime.ru.md) → проверить шаги, результаты и причины остановки.

## Хочу подключить

| Задача | Инструкция |
|---|---|
| Запустить локально | [Сборка и SQLite](tutorials/00-getting-started-ru.md) · [Первое сохранение, EN](tutorials/01-first-memory.md) |
| Подключить Codex, Claude Code или Cursor | [Настройки клиента, EN](tutorials/02-agent-integration.md) · [Шпаргалка специалиста](user/explainer.md#шпаргалка-специалиста) |
| Запустить поиск | [Модели](developer/integrations.md) · [Обработка через API, EN](tutorials/03-knowledge-base.md) · [AUTO, PRECISE и другие стратегии](user/search-strategies-guide.md) |
| Интегрировать приложение | [Справочник REST и MCP, EN](developer/api-reference.md) · [Контракт API, EN](api-contract.md) · [JSON](contract.json) |
| Подключить рабочие файлы | [Варианты установки Workspace, EN](operations/markdown-workspace-deployment-recipes.md) · [История Git](developer/recipes/git-commits-to-brain.md) |

## Хочу внедрить в компании

- [Выбрать масштаб](user/explainer.md#от-личного-сервера-до-компании) → [сравнить профили, EN](operations/profile-presets.md) → [развернуть сервер для команды, EN](tutorials/04-team-deploy.md).
- [Подключить пользователей, EN](enterprise/team-onboarding.md) → [проверить доступ и отзыв прав](testing/document-workflow-scenarios.md) → [настроить корпоративный вход и группы](enterprise/enterprise-identity.md).
- [Проверить аудит и хранение](enterprise/enterprise-storage-audit.md) → [восстановить резервную копию, EN](operations/deployment.md#backup-and-recovery).
- [Эксплуатация WebUI, EN](operations/webui-operations.md) · [Периодические задачи](operations/cron-profiles.md) · [Наблюдение на macOS, EN](operations/macos-levara-watchdog.md).
- [Результаты тестов и ограничения](testing/README.md) · [Матрица приёмки](testing/README.md#матрица-приёмки-профилей) · [Анализ продукта, EN](architecture/product-ladder.md).

## Для разработчиков и инженеров

| Вопрос | С чего начать |
|---|---|
| Что доступно в моём профиле? | [Карта возможностей, EN](architecture/capability-map.md) · [Матрица по интерфейсам](product/capability-matrix.md) · [Модель памяти](product/memory-model.md) |
| Как добавить данные? | [Импорт проекта, EN](developer/project-ingest.md) · [Анализ кода и Git, EN](developer/code-git-knowledge.md) · [Ручная загрузка таксономии, EN](developer/taxonomy-import.md) |
| Как ограничить действия агента? | [Права на выполнение задач, EN](developer/authority-manifests.md) · [Предпросмотр записи в память](developer/memory-commit.md) · [Сценарии Workspace](user/markdown-workspace-user-scenarios.md) |
| Почему система устроена так? | [Архитектурные решения, EN](README.md#architecture-decisions) · [Требования по подсистемам, EN](../openspec/specs/) · [Архив изменений](../openspec/changes/archive/) |
| Какие проверки нужны при выпуске? | [Работа с энкодером](operations/embed-ops-runbook.md) · [Проверка после установки, EN](product/deploy-test-plan-2026-10-08.md) · [Ограничения и планы](product/unimplemented-roadmap.md) |

[Карта каталогов, EN](README.md#directory-map) помогает найти документ после переноса. В [разделе проверок](testing/README.md) можно сопоставить планы испытаний с результатами запусков.

## Чтение без сети

Откройте `levara-guide.html` в браузере. Один файл содержит обе версии начального руководства, схемы, примеры, диагностику и шпаргалку. Ссылки с пометкой «онлайн» ведут к подробным инструкциям на GitHub. Для выполнения запросов нужен доступ к вашему серверу.

Для сборки нужны Python 3 и Pandoc (проверено с 3.14). Выполните команду в корне репозитория. Реальные данные Levara для сборки не требуются.

```bash
python3 scripts/build_guide.py > levara-guide.html
```

[Правила обновления документации, EN](README.md#conventions)
