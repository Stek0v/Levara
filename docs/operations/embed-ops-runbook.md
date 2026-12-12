# Embed-сервис: инциденты и правила эксплуатации

## Как определить активную модель

Сначала проверьте `/health/details` у нужного сервера, затем отправьте
синтетический текст на настроенный адрес эмбеддингов. Сверьте имя модели,
фактическую длину вектора, `-dim` и контракт выбранной коллекции.
Старая коллекция с тем же числом координат может относиться к другой модели.
До смены энкодера подготовьте [параллельный индекс и откат](deployment.md).
Если провайдер поддерживает отдельный запросный псевдоним `:query`, он
должен указывать на тот же энкодер.

На [локальной проверке 12 декабря 2026 года](../testing/README.md#проверка-режимов-levara)
`embeddinggemma-2-q8_0` и его псевдоним `:query` вернули по 768 координат.
PRECISE пересортировал результаты отдельным MiniLM. Адреса и модели выбирает
оператор. Значения ниже относятся к прежнему стенду `embed_bench` на порту
9101 с `embeddinggemma-300m` и Transformers на MPS.

## Отдельный экспериментальный encoder `gemma-full`

Рецепт `gemma-full` использует закреплённую ревизию из локального HF-кеша,
mean pooling и оба dense projection слоя. Его API-имя —
`embeddinggemma-300m-full-v1`; query alias — то же имя с `:query`.
Это другая embedding-идентичность: существующие коллекции legacy Gemma
нельзя переключать на неё без отдельной переиндексации.

Старый `scripts/load-profiles/embed_bench/requirements.txt` фиксирует
Transformers 4.49.0, который не поддерживает `gemma3_text`. Для `gemma-full`
нужно отдельное совместимое окружение. На 2026-09-29 проверены локально
Transformers 5.17.0 и Torch 2.14.0: загрузка кешированных весов на CPU,
query/document inference, конечные нормированные векторы размерности 768.
Это smoke-проверка исполнения, а не сравнение качества с legacy encoder.
Все файлы закреплённой ревизии должны быть в кеше заранее: рецепт не
скачивает недостающие веса. Обычные unit-тесты подменяют backbone и не
подтверждают совместимость установленного Transformers с реальными весами.

## Наблюдавшиеся отказы и их подписи

| Отказ | Подпись | Лечение |
|---|---|---|
| HANG: MPS busy-loop (2026-09-24, 3 ч) | процесс жив, 600%+ CPU, health таймаутит, TERM не работает | `kill -9`; watchdog делает это автоматически |
| Сломанные эмбеддинги молча (fp16-MPS / отсутствие BOS) | health OK, но косинусы деградируют/инвертируются | самотест пары похожих текстов (см. ниже) |
| Краш на старте (CPU-тензоры против MPS-модели) | exit 78/1 сразу, лог: "Passed CPU tensor to MPS op" | входы должны ехать на device модели; probe до .to("mps") |

## Правила

1. **Один хозяин MPS.** В прод-окне никакие эксперименты не грузят модели на
   тот же MPS-девайс (триггер инцидента 2026-09-24 — A/B-прогон параллельно
   прод-эмбеддеру). Эксперименты — `device=cpu`.
2. **Watchdog обязателен**: `scripts/ops/embed_watchdog.sh` + LaunchAgent
   `com.stek0v.levara-embed-watchdog` (каждые 2 мин; grace 90 c на загрузку).
3. **Circuit breaker в levera** (`pkg/embed/breaker.go`): 3 подряд неудачи →
   30 c fail-fast вместо 30-секундных ожиданий на каждый вызов.
4. **После любого рестарта embed** — самотест:
   ```bash
   curl -s localhost:9101/health                       # dim правильный
   # похожая пара > 0.7, непохожая < 0.6:
   python3 - <<'EOF'
   import json,urllib.request,math
   e=lambda t: json.load(urllib.request.urlopen(urllib.request.Request('http://127.0.0.1:9101/v1/embeddings',data=json.dumps({'input':t}).encode(),headers={'Content-Type':'application/json'})))['data'][0]['embedding']
   a,b,c=e('нужно настроить docker compose для postgres'),e('настрой docker compose под postgres'),e('рецепт борща со свёклой')
   cos=lambda x,y: sum(i*j for i,j in zip(x,y))/(math.sqrt(sum(i*i for i in x))*math.sqrt(sum(j*j for j in y)))
   print(f'similar={cos(a,b):.3f} dissimilar={cos(a,c):.3f}')
   EOF
   ```
5. Каскад-детекция со стороны потребителей: recallMemory стал ждать ~30 c и
   падать TaskGroup-ошибками = почти наверняка embed (см. инцидент).
