# SwarmPilot — архитектура (черновик v2)

SwarmPilot — менеджер нескольких кластеров Docker Swarm: UI состояния, API деплоя, автомасштабирование реплик.

Изменения v2: несколько кластеров; агент в каждом кластере (pull); Prometheus опционален; метрики и управление репликами через API; CI передаёт в запросе всё нужное для деплоя.

## 1. Решения PO и допущения

| # | Решение PO |
|---|---|
| R1 | Один менеджер управляет несколькими кластерами. Кластеры задаются в конфигурации менеджера. |
| R2 | В каждом кластере агент. Он сам подключается к менеджеру (URL API и токен). Менеджеру не нужен входящий доступ в кластер и его Docker socket. |
| R3 | Prometheus опционален. Метрики можно присылать через API, внешняя система может напрямую управлять репликами. |
| R4 | CI за рамками проекта: вызывает API и передаёт всё нужное, включая доступ к registry и env. |

| # | Допущение (не подтверждено PO) |
|---|---|
| A1 | До 20 кластеров, до 200 сервисов в каждом. |
| A2 | Деплой из compose/stack-файла с готовыми образами, без сборки. |
| A3 | Локальные пользователи и API-токены, роли `admin` / `deployer` / `viewer`. Права по стекам не нужны. |
| A4 | Go + React/TypeScript + SQLite, одна реплика менеджера. |
| A5 | Видим и управляем всеми стеками кластера, в том числе созданными не через SwarmPilot. |
| A6 | Простой менеджера допустим: работающие сервисы от него не зависят. |
| A7 | Команды для недоступного кластера не копим, а сразу отклоняем. |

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

Два бинарника из одного репозитория: `manager` и `agent`.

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

Агент не принимает решений и не имеет входящих портов (кроме локального healthcheck).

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
| Менеджер | нет запросов 30 с → кластер `offline`: данные помечены устаревшими, новые операции — `503 cluster_offline`, автоскейл стоит, таймеры `for` сбрасываются |
| Агент | повторы с экспоненциальной паузой 1–60 с и jitter; начатый деплой доводит до конца, результат отправляет после восстановления; самостоятельно не масштабирует |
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
    M->>M: права, валидация, ревизия, команда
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
- `prune` только по флагу. При активной политике деплой сохраняет текущее число реплик.

### 5.2. Registry-креды и env

| Данные | Хранение | Передача |
|---|---|---|
| Registry-креды | **только в памяти** менеджера и агента до конца команды; не в БД, не в журнале агента, не в логах | TLS; затем Swarm хранит их в spec сервиса для pull на нодах |
| env и files | в ревизии, AES-256-GCM (нужны для отката и повторного деплоя) | TLS |

- Рестарт менеджера до окончания деплоя → `failed: credentials_lost`, CI повторяет с новым `Idempotency-Key`.
- Масштаб, рестарт и откат переиспользуют креды из текущего spec (`RegistryAuthFrom`). При откате можно передать новые.
- ⚠️ Краткоживущий токен (job-токен CI, ECR на 12 часов) протухнет, и при масштабировании новая нода не скачает образ. Нужен долгоживущий read-only pull-токен.
- env, переданный обычными переменными сервиса, виден в `docker service inspect`. Для чувствительного — secrets.

## 6. Автомасштабирование

Только `replicated`-сервисы. **Цикл выполняется в менеджере**: там политики, метрики из API, override и история. Цена: при недоступности менеджера или связи реплики не меняются. Отвергнуто: цикл в агенте — два места с состоянием и синхронизация политик.

### 6.1. Источники метрик

| Источник | Как попадает в менеджер | Нужен Prometheus |
|---|---|---|
| `push` | внешняя система шлёт в API | нет |
| `prometheus` | менеджер отдаёт агенту запросы, агент выполняет и присылает значения | да |

URL Prometheus задаётся **агенту** (`SP_AGENT_PROMETHEUS_URL`), не менеджеру и не в запросе: менеджер не может ходить внутрь кластера. Без него политики с `source: prometheus` не сохраняются.

Без Prometheus и без внешнего поставщика встроенного скейла по CPU/памяти нет: агент на manager-ноде не видит статистику контейнеров на других нодах.

### 6.2. Политика

```yaml
enabled: true
mode: enforce            # enforce | dry-run
min: 2
max: 10
interval: 30s
metrics:
  - name: queue
    source: push
    ttl: 90s
    scaleUp:   { threshold: 500, for: 1m }
    scaleDown: { threshold: 50,  for: 10m }
  - name: cpu
    source: prometheus
    template: cpu_percent_of_limit    # или query: свой PromQL
    perReplica: true                  # значение = среднее на реплику
    scaleUp:   { threshold: 70, for: 2m }
    scaleDown: { threshold: 30, for: 10m }
scaleUp:   { step: 2, cooldown: 3m }
scaleDown: { step: 1, cooldown: 10m }
onMissingData: { action: hold }       # hold | setReplicas (+ replicas, after)
```

Шаблоны CPU/памяти — по метрикам cAdvisor, требуют лимитов ресурсов. PromQL должен вернуть ровно одно конечное значение, иначе «нет данных».

### 6.3. API метрик

```http
POST /api/v1/clusters/{cluster}/services/{service}/metrics
{ "samples": [ { "name": "queue", "value": 740, "timestamp": "2026-12-23T10:00:00Z" } ] }
```

- `timestamp` необязателен (по умолчанию — время приёма); из будущего более чем на 30 с или старше TTL — `422`; старее уже принятого — игнорируется.
- Значение свежее, пока не истёк `ttl` метрики (по умолчанию 90 с, не меньше `interval`). Дальше — «нет данных».
- Держим только последнее значение в памяти; после рестарта — `hold` до новых данных.
- Метрика должна быть объявлена в политике; есть лимит частоты.

### 6.4. Прямое управление репликами и приоритет

```http
POST /api/v1/clusters/{cluster}/services/{service}/scale
{ "replicas": 8, "hold": "10m" }
```

Приоритет (сверху сильнее):

1. Защищённые сервисы (стеки самого SwarmPilot) — менять нельзя.
2. `maxReplicas` кластера.
3. Идущий деплой — прямой scale получает `409`.
4. Прямое управление (override).
5. Политика автоскейла.
6. `replicas` из compose-файла.

- Если политика активна, прямой scale создаёт **override** на `hold` (по умолчанию 10 мин, максимум 24 ч): автоскейлер молчит. Повторный вызов продлевает, `DELETE .../override` снимает.
- Override не ограничен `min`/`max` политики. После окончания политика продолжает с текущего числа, выход за границы приводится к ним; cooldown стартует заново.
- Если репликами всегда управляет внешняя система, политику выключают или не создают.
- Между несколькими внешними клиентами действует «последний победил».

### 6.5. Алгоритм

```mermaid
flowchart TD
    T[Тик политики] --> B{"Offline, деплой, override или replicas = 0?"}
    B -->|да| H[Ничего не делать]
    B -->|нет| L{Реплики вне min..max?}
    L -->|да| FIX[Привести к границе]
    L -->|нет| UP{Любая метрика выше up дольше for?}
    UP -->|да| P{Pending-задачи, max или cooldown?}
    P -->|да| H
    P -->|нет| INC[+step, не больше max]
    UP -->|нет| ND{Есть метрика без данных?}
    ND -->|да| MD[onMissingData]
    ND -->|нет| DOWN{Все ниже down дольше for?}
    DOWN -->|нет| H
    DOWN -->|да| CD{Cooldown, min или прогноз выше up?}
    CD -->|да| H
    CD -->|нет| DEC[-step, не меньше min]
```

- Вверх — по любой метрике, вниз — только по всем.
- Cooldown считается от последнего изменения реплик и переживает рестарт; таймеры `for` — в памяти.
- Против «пилы»: порог down ниже up; для `perReplica` уменьшаем, только если `value * N / (N - step) < up`.
- Нет данных: по умолчанию держим, после 3 тиков — предупреждение. Если шаблонные метрики есть не по всем репликам, вниз не идём.
- Решения и отказы пишутся в `scaling_events`.

## 7. Модель данных

```mermaid
erDiagram
    clusters ||--o{ agent_tokens : has
    clusters ||--o{ stacks : has
    clusters ||--o{ scaling_policies : has
    clusters ||--o{ commands : queues
    stacks ||--o{ stack_revisions : has
    stack_revisions ||--o{ deployments : deployed_by
    deployments ||--o{ commands : uses
    scaling_policies ||--o{ scaling_events : produces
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
| `scaling_policies` | id, cluster_id, service_name, spec_json, enabled, version |
| `scaling_overrides` | cluster_id, service_name, replicas, expires_at, token_id |
| `scaling_events` | id, policy_id, from, to, reason, values_json, created_at |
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
| `GET .../policy`, `.../policy/events` / `PUT`, `DELETE .../policy` | viewer / deployer |
| `GET/POST/DELETE .../agent-tokens` | admin |
| `/users`, `/audit` | admin |
| `/tokens` (свои API-токены) | все |

- UI: cookie-сессия (`HttpOnly`, `Secure`, `SameSite=Strict`) + CSRF. Машины: `Bearer sp_...`; токен можно ограничить списком кластеров.
- Пароли — argon2id, лимит попыток. Первый admin — пароль из docker secret.
- `viewer` видит env замаскированным. `deployer` может смонтировать путь хоста и получить root — доверенная роль.

**Экраны:** вход; обзор кластеров (online/offline, версия агента, проблемы); ноды; стеки; стек (compose, план/diff, ревизии, откат); деплой; сервис (задачи, логи, масштаб, override); автомасштабирование (политика, график, история); сети/volumes/secrets/configs; администрирование (пользователи, токены, токены агентов, аудит). Переключатель кластера — в шапке.

## 9. Безопасность

- ⚠️ **Компрометация менеджера = root на всех кластерах.** Менеджер — самый защищаемый компонент: VPN для UI/API, аудит, минимум admin. Наружу для агентов публикуется только `/agent/v1`, если сети это позволяют.
- Агент держит Docker socket (= root на хосте). Локальная настройка `SP_AGENT_DENY_BIND_MOUNTS` позволяет кластеру запретить опасные деплои независимо от менеджера.
- TLS обязателен, агент проверяет сертификат (можно задать свой CA). Отключения проверки нет. TLS-прокси перед менеджером видит секреты — он в доверенной зоне.
- Секреты в БД — AES-256-GCM, ключ из docker secret, бэкапится отдельно.
- Секреты не пишутся в логи, аудит, планы, diff и журнал агента.
- Значения env из spec сервисов приходят в менеджер со снимком; в БД не сохраняются, `viewer` не показываются.
- `/metrics` менеджера — на внутреннем порту.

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
cmd/manager/   cmd/agent/
internal/
  protocol/            типы agent API, версии
  compose/             загрузка и валидация (общее)
  manager/             api, agentgw, auth, deployments, commands, inventory, autoscaler, metrics, store
  agent/               link, executor, swarm, collector, promql, journal
api/                   public.yaml, agent.yaml
migrations/  web/  deploy/  test/  docs/
```

Тесты: алгоритм и приоритеты на фейковых часах; golden для конвертации; протокол с обрывами и повторами; e2e — менеджер и два swarm в dind.

## 13. Этапы

| Этап | Содержимое | Критерий готовности |
|---|---|---|
| 0. Каркас и проверки | репо, dind, прототипы конвертации compose и связи агент–менеджер | прототип деплоит тестовый стек через агента |
| 1. MVP: связь и наблюдение | auth, конфиг кластеров, токены агентов, сессии, состояние, логи | два кластера в UI, обрыв связи отрабатывается |
| 2. MVP: деплой | команды, ревизии, откат, идемпотентность, креды и env, аудит | деплой из CI одним запросом |
| 3. MVP: масштабирование | прямой scale, push-метрики, политики, override, история | скейл работает без Prometheus |
| 4. MVP: Prometheus | PromQL через агента, шаблоны, графики | скейл по CPU под нагрузкой без «пилы» |
| Далее | уведомления, расписания, права по стекам, OIDC, HA, node-агент для метрик, авторотация токенов | |

## 14. Риски

- Менеджер — единая точка компрометации всех кластеров.
- Краткоживущие registry-токены ломают pull при масштабировании (§5.2).
- Без Prometheus и внешнего поставщика метрик автоскейла нет.
- Протокол и два компонента заметно увеличивают объём MVP и матрицу версий.
- Стабильность пакетов `docker/cli`; метки cAdvisor зависят от версии Docker.

## 15. Открытые вопросы к PO

| Вопрос | Пока исходим из |
|---|---|
| 1. Версия Docker Engine на целевых нодах? | фиксируем на этапе 0 |
| 2. Права по стекам/командам, SSO/OIDC? | нет (A3) |
| 3. Простой менеджера и ручное восстановление допустимы? | да (A6) |
| 4. Нужна полная Compose Spec? | нет, формат `docker stack deploy` |
| 5. Какие приватные registry? Есть ли долгоживущие pull-токены? | любые с логин/паролем, токен долгоживущий |
| 6. Уведомления в MVP? | нет |
| 7. Масштабировать ноды? | нет |
| 8. Куда публиковать образы SwarmPilot? | ghcr.io |
| 9. Нужен CPU/RAM-скейл без Prometheus (агент на каждой ноде)? | нет |
| 10. Прямое управление сильнее политики, 10 мин по умолчанию, вне min/max — верно? | да (§6.4) |
| 11. Копить команды для offline-кластера? | нет (A7) |
| 12. Сколько кластеров и сервисов ожидается? | A1 |
