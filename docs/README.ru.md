# Документация Levara

[English](README.md) · [О проекте](../README_RU.md) · [Помощь при ошибках](explainer.md#если-что-то-пошло-не-так) · [Чтение без сети](#чтение-без-сети)

Если у вас уже есть помощник с Levara, [откройте два чата](explainer.md#память-в-двух-чатах). По ID записи вы проверите, что помощник нашёл сохранённое решение. Установка для этого не нужна.

## Хочу понять

- [Levara простыми словами](explainer.md) — что переживёт смену чата и [когда достаточно разового чтения](explainer.md#один-вопрос-и-три-разных-источника).
- [Семь режимов на одном вопросе](explainer.md#семь-режимов-поиска) — когда искать по словам, по смыслу или просить готовый ответ.
- [Схемы работы](operating-modes.ru.md) — где хранятся данные и что означают результаты.

## Хочу пользоваться

- [Загрузить и найти файл](explainer.md#поиск-в-интерфейсе) → [проверить версию или поделиться с коллегой](document-management.md).
- [Поручить помощнику отбор источников](memory-workflow-skill.ru.md) → [проверить действия по примерам](features-guide.md).
- [Работать с файлами Markdown](markdown-native-workspace.md) → [подключить выбранные файлы](recipes/markdown-files-to-brain.md).
- [Продолжить длительную задачу](long-horizon-runtime.ru.md) → проверить шаги, результаты и причины остановки.

## Хочу подключить

| Задача | Инструкция |
|---|---|
| Запустить локально | [Сборка и SQLite](tutorials/00-getting-started-ru.md) · [Первое сохранение, EN](tutorials/01-first-memory.md) |
| Подключить Codex, Claude Code или Cursor | [Настройки клиента, EN](tutorials/02-agent-integration.md) · [Шпаргалка специалиста](explainer.md#шпаргалка-специалиста) |
| Запустить поиск | [Модели](integrations.md) · [Обработка через API, EN](tutorials/03-knowledge-base.md) · [AUTO, PRECISE и другие стратегии](search-strategies-guide.md) |
| Интегрировать приложение | [Справочник REST и MCP, EN](api-reference.md) · [Контракт API, EN](api-contract.md) · [JSON](contract.json) |
| Подключить рабочие файлы | [Варианты установки Workspace, EN](markdown-workspace-deployment-recipes.md) · [Рецепты](recipes/) |

## Хочу внедрить в компании

- [Выбрать масштаб](explainer.md#от-личного-сервера-до-компании) → [сравнить профили, EN](profile-presets.md) → [развернуть сервер для команды, EN](tutorials/04-team-deploy.md).
- [Подключить пользователей, EN](team-onboarding.md) → [проверить доступ и отзыв прав](document-workflow-scenarios.md) → [настроить корпоративный вход и группы](enterprise-identity.md).
- [Проверить аудит и хранение](enterprise-storage-audit.md) → [восстановить резервную копию, EN](deployment.md#backup-and-recovery).
- [Эксплуатация WebUI, EN](webui-operations.md) · [Периодические задачи](cron-profiles.md) · [Наблюдение на macOS, EN](macos-levara-watchdog.md).
- [Результаты тестов и ограничения](testing.md) · [Матрица приёмки](testing.md#матрица-приёмки-профилей) · [Анализ продукта, EN](product-ladder.md).

## Чтение без сети

Откройте `levara-guide.html` в браузере. Один файл содержит обе версии начального руководства, схемы, примеры, диагностику и шпаргалку. Ссылки с пометкой «онлайн» ведут к подробным инструкциям на GitHub. Для выполнения запросов нужен доступ к вашему серверу.

Для сборки нужны Python 3 и Pandoc (проверено с 3.14). Выполните команду в корне репозитория. Реальные данные Levara для сборки не требуются.

```bash
python3 scripts/build_guide.py > levara-guide.html
```

[Правила обновления документации, EN](README.md#conventions)
