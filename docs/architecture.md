# SwarmPilot — архитектура (черновик v3.2)

SwarmPilot — менеджер нескольких кластеров Docker Swarm: UI состояния, API деплоя, автомасштабирование реплик.

Изменения v3.2: пробуждение HTTP-сервисов с 0 реплик через активатор в каждом кластере (§6.11).

Изменения v3.1: scale-to-zero (`min_replicas: 0`, §6.5); согласованы префикс `swarmctl.`, UI только для чтения и действие labels мимо SwarmPilot.

Изменения v3: политики автоскейла задаются в stack YAML (`deploy.labels`); модель target/mode вместо порогов; CPU приходит через API без node-агентов; подтверждены override, отклонение команд offline-кластера и долгоживущий pull-токен.

## 1. Решения PO и допущения

| # | Решение PO |
|---|---|
| R1 | Один менеджер управляет несколькими кластерами. Кластеры задаются в конфигурации менеджера. |
| R2 | В каждом кластере агент. Он сам подключается к менеджеру (URL API и токен). Менеджеру не нужен входящий доступ в кластер и его Docker socket. |
| R3 | Prometheus опционален. Метрики можно присылать через API, внешняя система может напрямую управлять репликами. |
| R4 | CI за рамками проекта: вызывает API и передаёт всё нужное, включая доступ к registry и env. |
| R5 | CI передаёт долгоживущий read-only pull-токен. |
| R6 | Настраивается, что и как масштабировать. CPU можно присылать через API, агент на каждой ноде не нужен. |
| R7 | Прямой scale создаёт override над политикой. |
| R8 | Команды offline-кластера отклоняются. |
| R9 | Политики задаются прямо в stack YAML (`deploy.labels`), без отдельного конфига на микросервис. |
| R10 | Префикс labels — `swarmctl.`. |
| R11 | Политика из labels в UI только для чтения. |
| R12 | Labels действуют и в стеках, задеплоенных мимо SwarmPilot. |
| R13 | Нужен scale-to-zero (`min_replicas: 0`). |
| R14 | Scale-to-zero нужен и для HTTP-сервисов: перед ними reverse proxy, запрос к спящему сервису не должен заканчиваться ошибкой. |
| R15 | Reverse proxy в разных кластерах разный; дизайн не зависит от конкретного прокси. |

| # | Допущение (не подтверждено PO) |
|---|---|
| A1 | До 20 кластеров, до 200 сервисов в каждом. |
| A2 | Деплой из compose/stack-файла с готовыми образами, без сборки. |
| A3 | Локальные пользователи и API-токены, роли `admin` / `deployer` / `viewer`. Права по стекам не нужны. |
| A4 | Go + React/TypeScript + SQLite, одна реплика менеджера. |
| A5 | Видим и управляем всеми стеками кластера, в том числе созданными не через SwarmPilot. |
| A6 | Простой менеджера допустим: работающие сервисы от него не зависят. |

## 2. Компоненты

### 2.1. Контекст

```mermaid
flowchart LR
    U[Оператор] -->|HTTPS, UI| M[SwarmPilot Manager]
    CI[CI/CD] -->|HTTPS, API-токен| M
    EXT[Внешняя система] -->|метрики, реплики| M
    subgraph C1[Кластер A]
        A1[Агент] --> D1[Docker API]
        A1 -.->|опционально| P1[Prometheus]
    end
    subgraph C2[Кластер B]
        A2[Агент] --> D2[Docker API]
    end
    A1 -->|исходящий HTTPS| M
    A2 -->|исходящий HTTPS| M
```

### 2.2. Внутри

Три бинарника из одного репозитория: `manager`, `agent` и опциональный `activator` (только в кластерах, где нужно пробуждение по HTTP, §6.11).

```mermaid
flowchart TB
    subgraph Manager
        UI[Web UI] --> API[Public API]
        API --> AUTH[Auth и RBAC]
        API --> DEP[Deployments]
        API --> POL[Политики и override]
        API --> MET[Приём метрик]
        AS[Autoscaler] --> POL
        AS --> MET
        DEP --> Q[Очередь команд]
        AS --> Q
        API --> INV[Inventory по кластерам]
        GW[Agent API] --> Q
        GW --> INV
        GW --> MET
        DEP --> DB[(SQLite)]
        POL --> DB
        AUTH --> DB
        Q --> DB
    end
    subgraph Agent
        LINK[Связь с менеджером] --> EXE[Исполнитель команд]
        LINK --> COL[Сборщик состояния]
        LINK --> PQ[PromQL-клиент]
        EXE --> SG[Swarm gateway]
        COL --> SG
    end
    LINK --> GW
    SG --> D[Docker Engine API]
    PQ -.-> PR[Prometheus]
```

| Где | Отвечает за |
|---|---|
| Менеджер | UI, API, авторизация, пользователи, ревизии, политики, **решения** автоскейла, очередь команд, аудит |
| Агент | **выполнение**: конвертация compose, план, применение, масштаб; сбор состояния, событий, логов; запросы в Prometheus |

Агент не принимает решений и не имеет входящих портов (кроме локального healthcheck). Два исключения ради HTTP-пробуждения (§6.11): агент сам поднимает спящий сервис и слушает активатор во внутренней overlay-сети. Наружу порты не публикуются.

### 2.3. Конфигурация кластеров

```yaml
# manager.yaml
publicUrl: https://swarmpilot.example.com
clusters:
  - id: prod            # неизменяемый идентификатор
    name: Production
    maxReplicas: 100    # предохранитель для любого масштабирования
  - id: staging
    name: Staging
```

- Конфиг читается при старте; изменение списка кластеров = обновление конфига и рестарт менеджера.
- Убранный из конфига кластер отключается: токены не принимаются, история остаётся.
- Токены в конфиге не хранятся (см. §4).

## 3. Протокол агент–менеджер

### 3.1. Транспорт

HTTPS + JSON (gzip), все запросы инициирует агент. Команды — long polling. Префикс `/agent/v1`, авторизация `Authorization: Bearer spa_...`.

Отвергнуто: gRPC bidi-stream и WebSocket — быстрее, но капризнее с прокси и требуют своей логики переподключения и подтверждений. При наших объёмах long polling достаточно.

| Запрос | Назначение |
|---|---|
| `POST /agent/v1/session` | приветствие: версии, capabilities, Swarm cluster ID, незавершённые команды |
| `GET /agent/v1/commands?wait=30s` | команды, отмены, запросы логов, список PromQL |
| `POST /agent/v1/commands/{id}/status` | принято / прогресс / результат |
| `POST /agent/v1/state` | полный снимок или дельта |
| `POST /agent/v1/events` | события Swarm пачками |
| `POST /agent/v1/logs/{streamId}` | куски логов по порядку |
| `POST /agent/v1/metrics` | значения PromQL |

```mermaid
sequenceDiagram
    participant A as Агент
    participant M as Менеджер
    participant S as Swarm
    A->>M: POST session (токен, версии, swarm id)
    M-->>A: session id, интервалы
    A->>M: POST state (полный снимок)
    loop пока есть связь
        A->>M: GET commands wait=30s
        M-->>A: команды или пусто
        A->>M: status accepted
        A->>S: выполнить
        A->>M: status progress и result
        A->>M: POST state (дельта)
    end
```

### 3.2. Сессии

- При первой сессии менеджер запоминает Swarm cluster ID. Другой ID с токеном этого кластера отклоняется (защита от перепутанного токена). Сброс — действие admin.
- Активна одна сессия на кластер. Новая вытесняет старую, старая получает `409 session_superseded` и прекращает брать команды. Частые вытеснения = два агента на кластер → алерт в UI.

### 3.3. Команды, повторы, идемпотентность

Типы: `plan`, `deploy_stack`, `remove_stack`, `scale`, `restart`, `update_service`, `update_node`.

Поля: `id` (ULID), `type`, `resourceKey` (стек или сервис), `ttlSeconds` (относительный, чтобы не зависеть от часов), `payload`.

Статусы: `queued → delivered → running → succeeded | failed | expired | cancelled`; при потере связи во время выполнения — `unknown`.

- Доставка **at-least-once**: нет `accepted` за 15 с — команда отдаётся повторно.
- На один `resourceKey` — одна команда в работе. Не отданный `scale` заменяется более новым. Операции над стеком блокируют его сервисы.
- Выполнение идемпотентно:
  - `scale` несёт абсолютное число реплик;
  - `deploy_stack` приводит стек к ревизии, повтор даёт пустой план;
  - `restart` пишет ID команды в метку task template: если метка уже такая, ничего не делаем.
- Агент хранит на volume журнал ID и результатов (без payload и секретов) и на повтор отвечает сохранённым результатом.
- Конфликт `Version.Index`: перечитать spec, применить только своё изменение, до 3 раз.

### 3.4. Состояние, события, логи

- **Источник правды — Swarm.** Менеджер держит кэш в памяти.
- Агент опрашивает `/tasks` каждые 5 с и слушает `/events`. Дельты нумеруются (`seq`); пропуск → менеджер просит полный снимок. Полный снимок также при новой сессии и раз в минуту.
- События нужны для ленты в UI и быстрой реакции; их доставка не гарантируется, состояние восстанавливается снимком.
- **Логи по запросу:** UI → менеджер → задание в ответе long poll → агент читает `/services/{id}/logs` и шлёт куски. Не храним. Лимиты: 5 потоков на кластер, буфер 1 МБ (при переполнении — пометка о пропуске), отмена при уходе зрителя.

### 3.5. Потеря связи

| Сторона | Поведение |
|---|---|
| Менеджер | нет запросов 30 с → кластер `offline`: данные помечены устаревшими, новые операции — `503 cluster_offline`, автоскейл стоит, окна стабилизации сбрасываются |
| Агент | повторы с экспоненциальной паузой 1–60 с и jitter; начатый деплой доводит до конца, результат отправляет после восстановления; самостоятельно не масштабирует, кроме пробуждения по HTTP (§6.11) |
| Сервисы | работают как работали |

После переподключения агент сообщает незавершённые команды и результаты, затем полный снимок. Неотданные команды с истёкшим TTL — `expired`.

### 3.6. Совместимость версий

- Мажорная версия протокола в URL, минорные возможности — через `capabilities`. Неизвестные поля игнорируются, неизвестная команда → `failed: unsupported`.
- Менеджер поддерживает агенты текущего и предыдущего минорного релиза. Обновляем сначала менеджер, потом агентов.
- Слишком старый агент получает `426`, кластер показывается как `incompatible`.
- Самообновления агента через SwarmPilot в MVP нет.

## 4. Токены агентов

- Выпуск: admin в UI или `POST /api/v1/clusters/{cluster}/agent-tokens`. Формат `spa_<id>_<secret>`, показывается один раз, в БД только хэш.
- Токен привязан к одному кластеру и даёт доступ только к `/agent/v1`.
- **Ротация:** выпустить второй (активных не больше двух) → создать новый docker secret и обновить стек агента → убедиться по `lastUsedAt` → отозвать старый.
- **Отзыв:** действует сразу — запросы получают `401`, висящий long poll и потоки логов закрываются. Сервисы кластера продолжают работать.
- Срок жизни опционален, UI предупреждает за 14 дней. Авторотация — после MVP.

## 5. Деплой

CI передаёт всё в одном запросе:

```http
POST /api/v1/clusters/prod/stacks/shop/deployments
Authorization: Bearer sp_...
Idempotency-Key: pipeline-1234
```

```json
{
  "compose": "version: \"3.8\"\nservices: ...",
  "env": { "TAG": "1.4.2", "DB_PASSWORD": "..." },
  "files": { "nginx.conf": "base64..." },
  "registryAuth": [{ "server": "registry.example.com", "username": "ci", "password": "..." }],
  "prune": false,
  "dryRun": false
}
```

Повтор с тем же `Idempotency-Key` и телом возвращает тот же deployment; с другим телом — `409`. CI ждёт результат через `GET /api/v1/deployments/{id}?wait=60s`.

```mermaid
sequenceDiagram
    participant C as CI / UI
    participant M as Менеджер
    participant A as Агент
    participant S as Swarm
    C->>M: POST deployments
    M->>M: права, интерполяция, валидация compose и labels, ревизия, команда
    M-->>C: 202, deployment id
    A->>M: long poll
    M-->>A: deploy_stack
    A->>S: текущие ресурсы стека
    A->>A: конвертация и план
    A->>S: networks, secrets, configs, services
    loop до сходимости или таймаута
        A->>S: UpdateStatus и tasks
        A->>M: прогресс
    end
    A->>M: succeeded или failed
    C->>M: GET deployment
```

### 5.1. Конвертация и правила

- Менеджер проверяет файл, агент конвертирует и применяет пакетами `docker/cli` (`compose/loader`, `convert`) — семантика `docker stack deploy` (legacy compose v3, не вся Compose Spec). Версию пакетов пиним, покрываем golden-тестами.
- `build` — ошибка; `env_file` не поддерживаем; `configs`/`secrets` — `external` или из `files`.
- Secrets/configs неизменяемы: новое значение = новый объект с суффиксом-хэшем.
- Образы агент фиксирует по digest.
- Успех: нужное число задач `running`, обновление завершено. Таймаут 10 мин.
- Деплой не атомарен между сервисами. Откат сервиса — `update_config.failure_action: rollback`; откат стека — новый деплой старой ревизии.
- `prune` только по флагу.
- Менеджер интерполирует и проверяет compose вместе с labels (§6.3) до создания команды; `dryRun` показывает итоговые политики.
- Если у сервиса есть активная политика, деплой сохраняет текущее число реплик (в пределах `min..max`). Первый деплой берёт `replicas`, приведённое к тем же границам. Без политики действует `replicas` из файла.

### 5.2. Registry-креды и env

| Данные | Хранение | Передача |
|---|---|---|
| Registry-креды | **только в памяти** менеджера и агента до конца команды; не в БД, не в журнале агента, не в логах | TLS; затем Swarm хранит их в spec сервиса для pull на нодах |
| env и files | в ревизии, AES-256-GCM (нужны для отката и повторного деплоя) | TLS |

- Рестарт менеджера до окончания деплоя → `failed: credentials_lost`, CI повторяет с новым `Idempotency-Key`.
- Масштаб, рестарт и откат переиспользуют креды из текущего spec (`RegistryAuthFrom`). При откате можно передать новые.
- CI передаёт долгоживущий read-only pull-токен (R5). Краткоживущий (job-токен, ECR на 12 часов) не подходит: при масштабировании новая нода не скачает образ.
- env, переданный обычными переменными сервиса, виден в `docker service inspect`. Для чувствительного — secrets.

## 6. Автомасштабирование

Только `replicated`-сервисы. **Цикл выполняется в менеджере**: там метрики из API, override и история. Цена: при недоступности менеджера или связи реплики не меняются. Отвергнуто: цикл в агенте — два места с состоянием.

### 6.1. Пример

```yaml
services:
  rag-worker:
    image: registry/rag-worker:latest
    deploy:
      replicas: 2
      labels:
        swarmctl.enabled: "true"
        swarmctl.min_replicas: "2"
        swarmctl.max_replicas: "20"
        swarmctl.metric.type: "prometheus"
        swarmctl.metric.query: 'redis_queue_length{queue="rag"}'
        swarmctl.metric.target: "10"
        swarmctl.metric.mode: "total"
        swarmctl.scale_up.cooldown: "30s"
        swarmctl.scale_down.cooldown: "300s"
        swarmctl.scale_up.max_step: "5"
        swarmctl.scale_down.max_step: "1"
```

CPU через API (значение присылает внешняя система, Prometheus не нужен):

```yaml
      labels:
        swarmctl.enabled: "true"
        swarmctl.max_replicas: "10"
        swarmctl.metric.type: "api"
        swarmctl.metric.name: "cpu"
        swarmctl.metric.mode: "average"   # среднее на реплику, %
        swarmctl.metric.target: "70"
```

### 6.2. Спецификация labels

Только `deploy.labels` (метки сервиса; их изменение не перезапускает задачи). Значения — строки. Длительность: `30s`, `5m`, `1h`, от 0 до `24h`.

| Ключ `swarmctl.*` | Тип | По умолчанию | Правило |
|---|---|---|---|
| `enabled` | bool: `true`/`false` | — | обязателен, если есть любой `swarmctl.*` |
| `dry_run` | bool | `false` | решения только пишутся в историю |
| `min_replicas` | int | `1` | ≥ 0, ≤ max; `0` требует хотя бы одной метрики с mode `total` (§6.5) |
| `max_replicas` | int | — | обязателен; ≤ `maxReplicas` кластера |
| `interval` | duration | `15s` | ≥ 5s |
| `metric.type` | `prometheus` / `api` / `http` | — | обязателен; `http` — трафик через активатор (§6.11) |
| `metric.name` | `[a-z][a-z0-9_]{0,31}` | `default` | имя в API метрик, уникально в сервисе |
| `metric.query` | string, PromQL | — | для `prometheus`: ровно одно из `query`/`template` |
| `metric.template` | `cpu_percent_of_limit` / `memory_percent_of_limit`; для `http`: `concurrency` / `rps` | — | `prometheus`: нужен соответствующий лимит ресурсов, mode = `average`; `http`: обязателен, mode = `total` |
| `http.host` | список доменов через запятую | — | включает HTTP-пробуждение; домен уникален в кластере |
| `http.port` | int | — | обязателен с `http.host`: порт контейнера |
| `http.wake_timeout` | duration | `60s` | 1s..10m, сколько держать запрос |
| `http.max_queue` | int | `100` | ≥ 1, ждущих запросов на реплику активатора |
| `http.ready_path` | путь | — | HTTP-проверка готовности (ответ 2xx/3xx) |
| `metric.target` | число | — | обязателен, > 0, в единицах метрики |
| `metric.mode` | `total` / `average` | — | обязателен (кроме `template`): ошибка в mode даёт неверный масштаб, поэтому без умолчания |
| `metric.tolerance` | число | `0.1` | 0..0.5 |
| `metric.activation` | число | `0` | ≥ 0, только `total`; при `min_replicas: 0` значение `v ≤ activation` значит «нагрузки нет» |
| `metric.ttl` | duration | `max(90s, 3×interval)` | ≥ interval |
| `scale_up.cooldown` | duration | `30s` | |
| `scale_up.max_step` | int | `5` | ≥ 1 |
| `scale_up.stabilization` | duration | `0s` | ≤ 1h |
| `scale_down.cooldown` | duration | `300s` | |
| `scale_down.max_step` | int | `1` | ≥ 1 |
| `scale_down.stabilization` | duration | = `scale_down.cooldown` | ≤ 1h |
| `on_missing.action` | `hold` / `set_replicas` | `hold` | |
| `on_missing.replicas` | int | — | обязателен для `set_replicas`, в `min..max` |
| `on_missing.after` | duration | `5m` | |

Несколько метрик (до 5): `swarmctl.metrics.<name>.{type,query,template,target,mode,tolerance,activation,ttl}`. `swarmctl.metric.*` — краткая запись для одной метрики; смешивать обе формы нельзя.

`$` в значениях интерполируется compose: в PromQL (`=~"rag.*$"`) писать `$$`.

### 6.3. Валидация и ошибки

Ошибки: неизвестный ключ `swarmctl.*`; неверный тип или диапазон; нет обязательного; `min > max`; `min_replicas: 0` без метрики `total`; `activation` у `average`; `max` выше лимита кластера; `swarmctl.*` в `services.<s>.labels` вместо `deploy.labels`; `mode: global`; защищённый стек; `prometheus`, а у агента нет Prometheus; `http.host` без `http.port`, без сети `swarmpilot-activation`, в кластере без активатора или с уже занятым доменом; `http.host` при `min_replicas: 0` без метрики `http` (иначе сервис уснёт под трафиком); `http` без `http.host`. При `enabled: "false"` синтаксис всё равно проверяется.

| Когда | Что происходит |
|---|---|
| Деплой через SwarmPilot | `422` со списком всех ошибок `{service, label, value, message}`. Ничего не применяется, ревизия не создаётся |
| Метки изменены мимо SwarmPilot | отклонить нельзя: политика `invalid`, сервис не масштабируется (прошлую версию не применяем), ошибка в UI, истории и `/metrics` |
| PromQL: ошибка, не одна серия, NaN, отрицательное | деплой это не ловит; в работе это «нет данных», текст ошибки виден в UI |
| `replicas` вне `min..max` | предупреждение, при деплое приводится к границе |

### 6.4. Модель target/mode

`N` — текущее желаемое число реплик, `v` — значение метрики.

| mode | Смысл `v` / `target` | Отклонение `ratio` | Расчёт |
|---|---|---|---|
| `total` | общая нагрузка (длина очереди) / нагрузка на одну реплику | `v / (N × target)` | `raw = ceil(v / target)` |
| `average` | среднее на реплику (CPU %) / желаемое среднее | `v / target` | `raw = ceil(N × v / target)` |

1. Если `|ratio − 1| ≤ tolerance`, то `raw = N`. При `N = 0` и при засыпании действуют правила §6.5.
2. Несколько метрик: `desired = max(raw)`, затем в пределы `min..max`.
3. Стабилизация: `up = min(desired)` за окно `scale_up.stabilization`, `down = max(desired)` за окно `scale_down.stabilization`.
4. Если `up > N`: после `scale_up.cooldown` ставим `min(up, N + scale_up.max_step)`.
5. Иначе если `down < N`: после `scale_down.cooldown` ставим `max(down, N − scale_down.max_step)`.

- Cooldown считается от **любого** последнего изменения реплик, включая внешние, и переживает рестарт.
- Окна живут в памяти. Вниз не идём, пока окно не заполнено (после рестарта, offline, деплоя, override, паузы, смены метрики).
- `average`: берём только значения, измеренные после того, как сервис сошёлся на текущем `N` (`running = N`). Иначе старое значение CPU разгонит сервис повторно.
- Вниз — только когда сервис сошёлся. Вверх не идём, если есть задачи без подходящей ноды или сервис не сходится дольше 5 минут.
- `N` вне `min..max` приводится к границе сразу, без `max_step` и cooldown.

Пример PO, `N=2`, очередь 95: `raw=10`, шаг ограничен → 7; через 30s → 10. Очередь упала до 20 (`raw=2`): через 300s окна → 9, дальше по одной реплике раз в 300s.

**Это заменяет пороги v2** (`up`/`down`/`for`), а не дополняет:

- один `target` вместо двух порогов помещается в labels;
- реакция пропорциональна нагрузке, а не фиксированным шагом;
- от «пилы» защищают `tolerance`, stabilization и cooldown, `for` не нужен;
- один алгоритм для labels и UI/API, а не два.

Цена: нельзя задать широкую «мёртвую зону» с несимметричными порогами; `tolerance` покрывает это лишь частично.

### 6.5. Scale-to-zero

Только при `min_replicas: 0`. У спящего сервиса нет своих CPU/памяти, а `ceil(0 × v / target) = 0`, поэтому `average` разбудить его не может. Будит только метрика `total`, которая существует без реплик: длина очереди, HTTP-трафик через активатор (§6.11).

```yaml
        swarmctl.min_replicas: "0"
        swarmctl.max_replicas: "20"
        swarmctl.metrics.queue.type: "prometheus"
        swarmctl.metrics.queue.query: 'redis_queue_length{queue="rag"}'
        swarmctl.metrics.queue.target: "10"
        swarmctl.metrics.queue.mode: "total"
        swarmctl.metrics.cpu.type: "prometheus"
        swarmctl.metrics.cpu.template: "cpu_percent_of_limit"
        swarmctl.metrics.cpu.target: "70"
```

**Активность:** сервис активен, если хотя бы у одной метрики `total` `v > activation`. Метрика `total` с `v ≤ activation` даёт `raw = 0`.

| Переход | Правило |
|---|---|
| 0 → k (пробуждение) | сервис активен: `k = min(desired, scale_up.max_step)`, где `desired` считается только по `total`. Без `scale_up.cooldown`, окна стабилизации и tolerance — задержка старта и так велика |
| k → … (пока `N ≥ 1`) | обычный алгоритм, `average` участвует |
| 1 → 0 (засыпание) | все метрики свежие, все `total` неактивны всё окно `scale_down.stabilization`, ни одна `average` не требует больше 1 реплики, сервис сошёлся, `scale_down.cooldown` прошёл |

- При `N = 0` метрики `average` не запрашиваются и пропажей не считаются. После пробуждения они участвуют, когда `running = N`.
- Пример: очередь 0 → через 300s окна и cooldown реплики постепенно доходят до 0. Пришло 35 задач → на ближайшем тике `0 → 4`.
- Задержка пробуждения = `interval` (и опрос Prometheus) + скачивание образа + старт.
- Ручной `scale 0` при `min_replicas: 0` не выключает сервис: при активности он проснётся. Чтобы удержать на 0 — override или пауза. При `min_replicas ≥ 1` значение 0, как и раньше, автоскейл не трогает.
- Синхронному HTTP-сервису нужен активатор (§6.11): без него запрос к спящему сервису получит ошибку.
- Задачи «в работе» не видны в длине очереди: включайте их в метрику `total` или задайте достаточные `scale_down.stabilization` и `stop_grace_period`.
- Пустой результат PromQL — это «нет данных», а не 0: сервис не уснёт и не проснётся. `... or vector(0)` лечит пустую очередь, но скрывает упавший экспортер.
- Нет данных при `N = 0` и `on_missing: hold` — сервис спит дальше. Где это критично, задайте `on_missing.action: set_replicas` с `replicas ≥ 1`. Деплой с `min_replicas: 0` и `hold` даёт предупреждение.

### 6.6. Пропажа данных

- Значение свежее, пока не истёк `ttl`.
- Нет части метрик: по остальным можно идти только вверх.
- Нет всех: `hold`; через `on_missing.after` — предупреждение, а при `set_replicas` разовый переход на `on_missing.replicas`.
- Ожидание сходимости в `average` пропажей не считается.

### 6.7. Алгоритм

```mermaid
flowchart TD
    T[Тик] --> B{"Offline, деплой, override, пауза, invalid, или replicas = 0 при min больше 0?"}
    B -->|да| H[Ничего не делать]
    B -->|нет| Z{N = 0 и min = 0?}
    Z -->|да| A{Есть активная метрика total?}
    A -->|да| WAKE["min(desired, max_step)"]
    A -->|нет| H
    Z -->|нет| L{N вне min..max?}
    L -->|да| FIX[Привести к границе]
    L -->|нет| D{Есть свежие метрики?}
    D -->|нет| MD[on_missing]
    D -->|да| C[desired = max по метрикам, стабилизация]
    C --> UP{up больше N?}
    UP -->|да| UC{Cooldown прошёл и сервис не застрял?}
    UC -->|да| INC["min(up, N + max_step)"]
    UC -->|нет| H
    UP -->|нет| DOWN{"down меньше N, все метрики есть, окно полно, сервис сошёлся, cooldown прошёл?"}
    DOWN -->|да| DEC["max(down, N - max_step)"]
    DOWN -->|нет| H
```

Решения и отказы пишутся в `scaling_events`.

### 6.8. Источники метрик

| `metric.type` | Как попадает в менеджер | Нужен Prometheus |
|---|---|---|
| `api` | внешняя система шлёт в API | нет |
| `prometheus` | менеджер отдаёт агенту запросы, агент выполняет и присылает значения | да |

URL Prometheus задаётся **агенту** (`SP_AGENT_PROMETHEUS_URL`): менеджер не ходит внутрь кластера. Шаблоны CPU/памяти строятся на метриках cAdvisor.

```http
POST /api/v1/clusters/{cluster}/services/{service}/metrics
{ "samples": [ { "name": "cpu", "value": 84, "timestamp": "2026-12-23T10:00:00Z" } ] }
```

- `service` — полное имя в Swarm (`shop_rag-worker`); `name` — `metric.name`.
- `timestamp` необязателен (по умолчанию время приёма); из будущего более чем на 30 с или старше TTL — `422`; старее принятого — игнорируется.
- Отрицательные и нечисловые значения, необъявленная метрика — `422`. Есть лимит частоты.
- Для CPU внешняя система присылает среднее по репликам (`average`) или сумму (`total`, тогда `target` — сколько на реплику).
- Храним только последнее значение в памяти; после рестарта `hold` до новых данных.

### 6.9. Источник правды и приоритет политик

**Если у сервиса есть хотя бы один `swarmctl.*`, его политика — только labels в spec сервиса Swarm.** Иначе действует политика из UI/API (в БД, та же модель и поля). Поля из двух источников не смешиваются.

| Ситуация | Поведение |
|---|---|
| `PUT`/`DELETE .../policy` у сервиса с labels | `409 managed_by_labels`; в UI только чтение. Меняется через YAML |
| Labels появились у сервиса с UI-политикой | действуют labels; политика в БД выключается и сама не включится |
| Редеплой изменил labels | применяются после деплоя; cooldown сохраняется, окна сбрасываются |
| Редеплой убрал labels | политики нет, действует `replicas` из файла |
| Откат (стека или Swarm rollback) | действуют labels из той spec, что сейчас в Swarm |
| `docker stack deploy` / `docker service update` мимо SwarmPilot | labels подхватываются из снимка так же. Такой деплой сбросит реплики на значение из файла, автоскейл затем исправит |
| `docker service scale` вручную | считается изменением реплик: после cooldown политика скорректирует. Чтобы удержать — override или пауза |

Для инцидентов без редеплоя есть две временные меры, обе в БД и переживают редеплой:

- **override** — зафиксировать число реплик на срок;
- **пауза** (`POST .../policy/pause`, `.../resume`) — не масштабировать, пока не снимут.

Приоритет (сверху сильнее):

1. Защищённые сервисы (стеки самого SwarmPilot).
2. `maxReplicas` кластера.
3. Идущий деплой — прямой scale получает `409`.
4. Override.
5. Пауза.
6. Политика из labels.
7. Политика из UI/API (только без labels).
8. `replicas` из compose-файла.

### 6.10. Прямое управление репликами

```http
POST /api/v1/clusters/{cluster}/services/{service}/scale
{ "replicas": 8, "hold": "10m" }
```

- При активной политике создаёт override на `hold` (по умолчанию 10 мин, максимум 24 ч). Повтор продлевает, `DELETE .../override` снимает.
- Override не ограничен `min`/`max` политики, только `maxReplicas` кластера. После него политика продолжает с текущего числа, выход за границы приводится сразу.
- Между несколькими внешними клиентами «последний победил».

### 6.11. Пробуждение HTTP-сервисов

#### Варианты

| Вариант | Плюсы | Минусы |
|---|---|---|
| **A. Свой активатор, всегда на пути запроса** | один компонент для любого прокси; сам считает трафик; нет переключения маршрутов | лишний hop; активатор критичен и для бодрых сервисов |
| B. Свой активатор только на время сна | нет hop, пока сервис работает | адаптер под каждый прокси для переключения маршрута; гонки при переключении; трафик берём из метрик прокси, они у всех разные |
| C. Плагины прокси (например [Sablier](https://github.com/sablierapp/sablier)) | готовый код | отдельная интеграция и настройка на каждый прокси; Traefik убирает из пула swarm-сервис с 0 реплик ([ограничение](https://plugins.traefik.io/plugins/69104ac3b7d4dd76110a1a09/sablier)); вторая система, меняющая реплики мимо нашей политики |

**Рекомендация: A**, общий компонент, без адаптеров. Контракт с прокси минимальный: «upstream = `activator:8080`, заголовок `Host` сохранён». Это умеет любой HTTP reverse proxy, поэтому кластеры различаются только настройкой самого прокси. Через активатор идут лишь сервисы с `swarmctl.http.host`, остальные — как раньше.

⚠️ Прокси не должен иметь прямого маршрута к такому сервису: трафик в обход не виден, и сервис уснёт под нагрузкой. Внутренние вызовы между сервисами к спящему — тоже через активатор.

```nginx
location / { proxy_pass http://activator:8080; proxy_set_header Host $host; proxy_read_timeout 120s; }
```

Для Traefik — router с нужными `Host` на сервисе активатора (а не на спящем сервисе).

```mermaid
sequenceDiagram
    participant C as Клиент
    participant P as Reverse proxy
    participant X as Активатор
    participant A as Агент
    participant S as Swarm
    C->>P: запрос
    P->>X: тот же запрос, Host сохранён
    alt сервис спит
        X->>X: в очередь ожидания
        X->>A: wake
        A->>S: replicas = 1
        A-->>X: задача running
        X->>X: проверка готовности
    end
    X->>S: запрос на shop_api:port
    S-->>C: ответ через X и P
```

```yaml
services:
  api:
    networks: [swarmpilot-activation]
    deploy:
      labels:
        swarmctl.enabled: "true"
        swarmctl.min_replicas: "0"
        swarmctl.max_replicas: "10"
        swarmctl.http.host: "api.example.com"
        swarmctl.http.port: "8000"
        swarmctl.metric.type: "http"
        swarmctl.metric.template: "concurrency"
        swarmctl.metric.target: "20"          # одновременных запросов на реплику
        swarmctl.scale_down.cooldown: "15m"   # столько тишины до сна
networks:
  swarmpilot-activation: { external: true }
```

#### Удержание запроса

| Ситуация | Поведение |
|---|---|
| Сервис спит | соединение ждёт до `http.wake_timeout` (60s); тело не читаем в память, пока некуда отправить |
| Готовность | задача `running` (с Docker healthcheck — только после `healthy`, он рекомендуется), затем TCP-connect или `http.ready_path` |
| Очередь полна (`http.max_queue` на сервис, общий лимит 1000 на реплику) | `503` + `Retry-After` |
| Не успел за `wake_timeout` | `504` + `Retry-After`; запуск не отменяется |
| Запуск не удался (3 упавшие задачи, не скачался образ) | всем ждущим `502`; следующая попытка не раньше чем через 30s; событие в UI |
| Соединение с upstream не установилось | можно повторить в пределах таймаута |
| Запрос уже отправлен в сервис | **не повторяем**: он мог выполниться |

«Без ошибки» гарантируется в пределах таймаута и очереди и при успешном старте. Таймауты клиента и прокси должны быть больше `wake_timeout` плюс время ответа. Поддерживаем HTTP/1.1, WebSocket и h2c (gRPC); TLS терминирует прокси; не-HTTP протоколы — нет.

#### Пробуждение и засыпание

- **Будит агент локально**, без менеджера: `0 → 1`, один запуск на сервис, сколько бы запросов ни пришло. Дальше масштабирует обычный автоскейлер.
- **Метрики** `http`: активатор раз в 5s отдаёт агенту пик одновременных запросов (включая ждущие) или rps; агент суммирует по репликам активатора и шлёт в менеджер как обычную метрику. Нет отчёта хотя бы от одной реплики — это «нет данных», сервис не засыпает.
- **Засыпает только по решению менеджера** (§6.5): все `total`, включая `http`, неактивны всё окно. WebSocket и долгие запросы держат `concurrency > 0`.
- **Без гонки при засыпании:** агент помечает маршрут «засыпает», ждёт подтверждения всех реплик активатора (новые запросы встают в очередь), проверяет, что запросов в работе нет, и только тогда ставит 0. Есть запросы — команда `failed: busy`.
- **Override и пауза:** override на 0 — это явный запрет будить (`503`). Агент хранит его в метке сервиса `swarmpilot.wake_hold=<до когда>`, поэтому он действует и без менеджера. Пауза останавливает автоскейл, но не пробуждение.
- Маршрут есть, пока есть `http.host`. При `enabled: "false"`, `dry_run` или `min_replicas ≥ 1` активатор только проксирует и не будит.
- Боты и внешние health-check тоже будят сервис: отсекайте их на прокси.

#### Отказы, offline, кластеры

| Что упало | Последствия |
|---|---|
| Реплика активатора | рвутся только её соединения; реплик ≥ 2 на разных нодах, состояния нет |
| Все активаторы | ⚠️ недоступны все сервисы за ними, включая бодрые |
| Агент | бодрые сервисы доступны по последней таблице маршрутов; разбудить и усыпить нельзя; Swarm перезапустит агента |
| Менеджер или связь с ним | пробуждение работает (labels лежат в Swarm), засыпания и масштаба выше 1 нет; события отправятся позже |

Каждый кластер самодостаточен: свои активаторы, домены и прокси. Межкластерной переадресации и пробуждения нет.

Активатор не имеет Docker socket. С агентом он говорит по отдельной internal-сети `swarmpilot-control` с токеном из docker secret (маршруты, wake, трафик); прикладные сервисы в эту сеть не входят.

## 7. Модель данных

```mermaid
erDiagram
    clusters ||--o{ agent_tokens : has
    clusters ||--o{ stacks : has
    clusters ||--o{ scaling_policies : has
    clusters ||--o{ scaling_state : has
    clusters ||--o{ scaling_events : logs
    clusters ||--o{ commands : queues
    stacks ||--o{ stack_revisions : has
    stack_revisions ||--o{ deployments : deployed_by
    deployments ||--o{ commands : uses
    users ||--o{ sessions : has
    users ||--o{ api_tokens : owns
    users ||--o{ audit_log : acts
```

| Таблица | Основные поля |
|---|---|
| `clusters` | id (из конфига), swarm_id, enabled, last_seen_at, agent_version |
| `agent_tokens` | id, cluster_id, token_hash, expires_at, revoked_at, last_used_at |
| `commands` | id, cluster_id, type, resource_key, status, deployment_id, result_json, created_at, expires_at (без секретов) |
| `users`, `sessions` | логин, хэш пароля, роль; сессии |
| `api_tokens` | id, user_id, token_hash, role, cluster_scope, expires_at |
| `stacks` | id, cluster_id, name, current_revision_id |
| `stack_revisions` | id, stack_id, number, compose, env_encrypted, files_encrypted, author_id |
| `deployments` | id, revision_id, status, idempotency_key, request_hash, plan_json, error |
| `scaling_policies` | только из UI/API: id, cluster_id, service_name, spec_json, enabled, version |
| `scaling_state` | cluster_id, service_name, last_change_at, last_replicas, paused_by |
| `scaling_overrides` | cluster_id, service_name, replicas, expires_at, token_id |
| `scaling_events` | id, cluster_id, service_name, policy_source, policy_hash, from, to, reason, values_json, created_at |
| `audit_log` | user_id, token_id, cluster_id, action, target, result, ip, created_at |

`request_hash` — HMAC на мастер-ключе, чтобы по нему нельзя было подбирать секреты.

## 8. Public API, роли, UI

REST `/api/v1`, OpenAPI (spec-first), ошибки `application/problem+json`, обновления в UI — SSE. Ресурсы кластера — под `/clusters/{cluster}`.

| Метод и путь | Роль |
|---|---|
| `POST /auth/login`, `/auth/logout`, `GET /auth/me` | все |
| `GET /clusters`, `.../nodes`, `.../stacks`, `.../services`, `.../services/{s}/tasks` | viewer |
| `PATCH .../nodes/{id}` | admin |
| `POST .../stacks/{name}/deployments`, `.../rollback`, `DELETE .../stacks/{name}` | deployer |
| `GET /deployments/{id}` | viewer |
| `GET .../services/{s}/logs`, `PATCH .../services/{s}`, `POST .../restart` | deployer |
| `POST .../services/{s}/scale`, `DELETE .../override`, `POST .../metrics` | deployer |
| `GET .../policy` (эффективная политика, источник, статус), `.../policy/events` | viewer |
| `PUT`, `DELETE .../policy`; `POST .../policy/pause`, `.../resume` | deployer |
| `GET/POST/DELETE .../agent-tokens` | admin |
| `/users`, `/audit` | admin |
| `/tokens` (свои API-токены) | все |

- UI: cookie-сессия (`HttpOnly`, `Secure`, `SameSite=Strict`) + CSRF. Машины: `Bearer sp_...`; токен можно ограничить списком кластеров.
- Пароли — argon2id, лимит попыток. Первый admin — пароль из docker secret.
- `viewer` видит env замаскированным. `deployer` может смонтировать путь хоста и получить root — доверенная роль.

**Экраны:** вход; обзор кластеров (online/offline, версия агента, проблемы); ноды; стеки; стек (compose, план/diff, ревизии, откат); деплой; сервис (задачи, логи, масштаб, override); автомасштабирование (источник labels/UI, статус и ошибки, пауза, график, история; для HTTP-сервисов — домен, «спит/просыпается», время старта); сети/volumes/secrets/configs; администрирование (пользователи, токены, токены агентов, аудит). Переключатель кластера — в шапке.

## 9. Безопасность

- ⚠️ **Компрометация менеджера = root на всех кластерах.** Менеджер — самый защищаемый компонент: VPN для UI/API, аудит, минимум admin. Наружу для агентов публикуется только `/agent/v1`, если сети это позволяют.
- Агент держит Docker socket (= root на хосте). Локальная настройка `SP_AGENT_DENY_BIND_MOUNTS` позволяет кластеру запретить опасные деплои независимо от менеджера.
- TLS обязателен, агент проверяет сертификат (можно задать свой CA). Отключения проверки нет. TLS-прокси перед менеджером видит секреты — он в доверенной зоне.
- Секреты в БД — AES-256-GCM, ключ из docker secret, бэкапится отдельно.
- Секреты не пишутся в логи, аудит, планы, diff и журнал агента.
- Значения env из spec сервисов приходят в менеджер со снимком; в БД не сохраняются, `viewer` не показываются.
- `/metrics` менеджера — на внутреннем порту.

- Активатор видит весь HTTP-трафик своих сервисов после TLS-терминации: тела и заголовки не логирует. Сеть `swarmpilot-activation` общая для всех таких сервисов, они видят друг друга.

## 10. Отказоустойчивость

- Одна реплика менеджера (SQLite, один автоскейлер). Бэкап: ежедневный `VACUUM INTO` с выносом за пределы ноды.
- Очередь в БД переживает рестарт, кроме кредов в памяти (§5.2).
- Агент — одна реплика на любой manager-ноде; Swarm переносит его при потере ноды. Журнал при переносе теряется — повторы безопасны за счёт идемпотентности.
- Нет кворума Swarm → изменения невозможны, показываем явно.
- Позже (HA): PostgreSQL и выбор лидера.

## 11. Развёртывание

Менеджер может жить где угодно: отдельный swarm или один Docker-хост. Docker socket ему не нужен.

```yaml
# deploy/manager.yml
version: "3.8"
services:
  manager:
    image: ghcr.io/OWNER/swarmpilot-manager:0.1.0
    ports: ["8443:8443"]
    environment:
      SP_CONFIG: /etc/swarmpilot/manager.yaml
      SP_ADMIN_PASSWORD_FILE: /run/secrets/sp_admin_password
      SP_MASTER_KEY_FILE: /run/secrets/sp_master_key
      SP_TLS_CERT_FILE: /run/secrets/sp_tls_cert
      SP_TLS_KEY_FILE: /run/secrets/sp_tls_key
    configs: [{ source: manager_config, target: /etc/swarmpilot/manager.yaml }]
    secrets: [sp_admin_password, sp_master_key, sp_tls_cert, sp_tls_key]
    volumes: ["data:/var/lib/swarmpilot"]
    deploy:
      replicas: 1
      update_config: { order: stop-first, failure_action: rollback }
      placement: { constraints: [node.labels.swarmpilot.data == true] }
      labels: { swarmpilot.protected: "true" }
volumes: { data: }
configs:
  manager_config: { file: ./manager.yaml }
secrets:
  sp_admin_password: { external: true }
  sp_master_key: { external: true }
  sp_tls_cert: { external: true }
  sp_tls_key: { external: true }
```

```yaml
# deploy/agent.yml — в каждом кластере
version: "3.8"
services:
  agent:
    image: ghcr.io/OWNER/swarmpilot-agent:0.1.0
    environment:
      SP_AGENT_MANAGER_URL: https://swarmpilot.example.com:8443
      SP_AGENT_TOKEN_FILE: /run/secrets/sp_agent_token
      # SP_AGENT_PROMETHEUS_URL: http://prometheus:9090
    secrets: [sp_agent_token]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - journal:/var/lib/swarmpilot-agent
    deploy:
      replicas: 1
      update_config: { order: stop-first }
      placement: { constraints: [node.role == manager] }
      labels: { swarmpilot.protected: "true" }
volumes: { journal: }
secrets:
  sp_agent_token: { external: true }
```

Активатор — опционально, в том же стеке агента:

```yaml
  activator:
    image: ghcr.io/OWNER/swarmpilot-activator:0.1.0
    environment: { SP_AGENT_URL: "http://agent:8081", SP_ACTIVATOR_TOKEN_FILE: /run/secrets/sp_activator_token }
    secrets: [sp_activator_token]          # тот же секрет подключается и агенту
    networks: [swarmpilot-control, swarmpilot-activation]   # плюс сеть прокси
    deploy:
      replicas: 2
      placement: { max_replicas_per_node: 1 }
      update_config: { order: start-first }
      labels: { swarmpilot.protected: "true" }
```

Prometheus — отдельный опциональный стек `deploy/monitoring.yml`; тогда агента подключаем к его overlay-сети.

## 12. Стек и репозиторий

| Выбор | Почему | Отвергнуто |
|---|---|---|
| Go | клиент Docker и код конвертации compose, статические бинарники | Python, Node |
| chi + oapi-codegen | контракт из OpenAPI для обоих API | тяжёлые фреймворки |
| HTTPS long polling | проходит через прокси, простая отладка | gRPC, WebSocket; входящее подключение к Docker API |
| SQLite, sqlc, goose | без внешних зависимостей | PostgreSQL для MVP, брокер очередей |
| React + TypeScript + Vite, TanStack Query, SSE | привычный стек | Vue, HTMX |

```text
cmd/manager/   cmd/agent/   cmd/activator/
internal/
  protocol/            типы agent API, версии
  compose/             загрузка и валидация (общее)
  policy/              модель политики, разбор labels, расчёт реплик
  manager/             api, agentgw, auth, deployments, commands, inventory, autoscaler, metrics, store
  agent/               link, executor, swarm, collector, promql, journal, wake
  activator/           proxy, очередь ожидания, маршруты
api/                   public.yaml, agent.yaml
migrations/  web/  deploy/  test/  docs/
```

Тесты: таблицы формулы и приоритетов на фейковых часах; разбор labels (пример PO — golden, fuzz); golden для конвертации; протокол с обрывами и повторами; e2e — менеджер и два swarm в dind.

## 13. Этапы

| Этап | Содержимое | Критерий готовности |
|---|---|---|
| 0. Каркас и проверки | репо, dind, прототипы конвертации compose и связи агент–менеджер | прототип деплоит тестовый стек через агента |
| 1. MVP: связь и наблюдение | auth, конфиг кластеров, токены агентов, сессии, состояние, логи | два кластера в UI, обрыв связи отрабатывается |
| 2. MVP: деплой | команды, ревизии, откат, идемпотентность, креды и env, аудит | деплой из CI одним запросом |
| 3. MVP: масштабирование | прямой scale, labels и target/mode, scale-to-zero, метрики из API, UI-политики, override, пауза, история | скейл по labels и CPU из API работает без Prometheus; сервис засыпает до 0 и просыпается по метрике `total` |
| 3a. MVP: пробуждение HTTP | активатор, labels `http.*`, метрики `concurrency`/`rps`, протокол засыпания; e2e с nginx и Traefik | запрос к спящему сервису получает `200` при живом и offline-менеджере; под нагрузкой сон/пробуждение не теряют запросы |
| 4. MVP: Prometheus | PromQL через агента, шаблоны, графики | скейл по CPU под нагрузкой без «пилы» |
| Далее | уведомления, расписания, права по стекам, OIDC, HA, node-агент для метрик, авторотация токенов | |

## 14. Риски

- Менеджер — единая точка компрометации всех кластеров.
- Отозванный или истёкший pull-токен ломает pull при масштабировании (§5.2).
- Scale-to-zero: сломанная метрика оставляет сервис спящим; HTTP-запросы к спящему сервису без активатора теряются; при засыпании можно оборвать задачи «в работе».
- Опечатка в PromQL проходит деплой и видна только в работе («нет данных»).
- Любой, кто может менять метки сервиса в кластере, управляет его автоскейлом.
- Неверный `mode` или единицы метрики из API дают неверный масштаб; сначала `dry_run`.
- Без Prometheus и внешнего поставщика метрик автоскейла нет.
- Протокол и два компонента заметно увеличивают объём MVP и матрицу версий.
- Стабильность пакетов `docker/cli`; метки cAdvisor зависят от версии Docker.
- Активатор — критичный компонент на пути всего трафика своих сервисов; ошибка или перегрузка видна пользователям.
- Холодный старт с большим образом может не уложиться в `wake_timeout`.
- Пока менеджер offline, разбуженный сервис работает в 1 реплику.

## 15. Открытые вопросы к PO

| Вопрос | Пока исходим из |
|---|---|
| 1. Какие reverse proxy стоят в кластерах и можно ли направить домены спящих сервисов только через активатор? | любые HTTP-прокси, можно |
| 2. Версия Docker Engine на целевых нодах? | фиксируем на этапе 0 |
| 3. Права по стекам/командам, SSO/OIDC? | нет (A3) |
| 4. Простой менеджера и ручное восстановление допустимы? | да (A6) |
| 5. Нужна полная Compose Spec? | нет, формат `docker stack deploy` |
| 6. Какие приватные registry? | любые с логин/паролем |
| 7. Уведомления в MVP? | нет |
| 8. Масштабировать ноды? | нет |
| 9. Куда публиковать образы SwarmPilot? | ghcr.io |
| 10. Сколько кластеров и сервисов ожидается? | A1 |
| 11. Достаточно ли ждать старта 60s; сколько стартуют самые медленные сервисы? | 60s, настраивается до 10m |
| 12. Нужны ли не-HTTP протоколы (TCP, очереди без метрики длины)? | нет |
| 13. Пауза не мешает пробуждению, а override на 0 — запрещает: так? | да |
| 14. Браузерам нужна страница «запускается» вместо ожидания? | нет, просто держим запрос |
