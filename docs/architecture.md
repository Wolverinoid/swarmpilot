# SwarmPilot — архитектура (черновик v1)

SwarmPilot — менеджер кластера Docker Swarm: UI состояния, API деплоя, автомасштабирование реплик по метрикам.

## 1. Допущения

Ответы PO ещё не получены.

| # | Допущение |
|---|---|
| A1 | Один кластер. В модели данных есть `cluster_id`, расширение без миграции смысла. |
| A2 | Метрики — из Prometheus (cAdvisor, node-exporter, произвольный PromQL). |
| A3 | Деплой из compose/stack-файла с готовыми образами, без сборки. |
| A4 | Локальные пользователи и API-токены; роли `admin` / `deployer` / `viewer`, действуют на весь кластер. |
| A5 | Go + React/TypeScript + SQLite. |
| A6 | Видим и управляем всеми стеками кластера, в том числе созданными не через SwarmPilot. |

A1–A6 считаю разумными для MVP. Следствие A5: SwarmPilot работает в **одной реплике** (см. §9).

## 2. Компоненты

### 2.1. Контекст

```mermaid
flowchart LR
    U[Оператор] -->|HTTPS, UI| SP[SwarmPilot]
    CI[CI/CD] -->|HTTPS, API-токен| SP
    SP -->|Docker Engine API| M[Swarm manager]
    SP -->|PromQL HTTP API| P[Prometheus]
    M --> W[Worker-ноды]
    P -->|scrape| C[cAdvisor и node-exporter на всех нодах]
    R[(Registry)] --> W
    SP -.->|digest образа| R
```

### 2.2. Внутри

Модульный монолит: один бинарник, один образ. UI встроен через `go:embed`.

```mermaid
flowchart TB
    subgraph SwarmPilot
        UI[Web UI - React SPA] --> API[HTTP API]
        API --> AUTH[Auth и RBAC]
        API --> INV[Inventory]
        API --> DEP[Deployer]
        API --> POL[Политики]
        AS[Autoscaler] --> POL
        AS --> MET[Metrics client]
        AS --> SW[Swarm gateway]
        DEP --> SW
        INV --> SW
        DEP --> ST[(SQLite)]
        AUTH --> ST
        POL --> ST
        AS --> ST
    end
    SW --> D[Docker Engine API]
    MET --> PR[Prometheus]
```

| Компонент | Ответственность |
|---|---|
| HTTP API | REST + SSE, валидация, аудит всех изменяющих запросов |
| Auth/RBAC | сессии, API-токены, проверка ролей |
| Inventory | кэш состояния кластера в памяти, рассылка изменений в UI |
| Deployer | разбор compose, план изменений, применение, отслеживание, откат |
| Autoscaler | периодический цикл по политикам |
| Metrics client | запросы в Prometheus, проверка полноты данных |
| Swarm gateway | единственная точка работы с Docker: таймауты, ретраи, конфликты версий, блокировка на сервис |
| Store | SQLite (WAL), миграции при старте |

## 3. Работа с Docker Engine API

### 3.1. Доступ

- Swarm-эндпоинты отвечают только на **manager-нодах**. SwarmPilot размещается на менеджере (`node.role == manager`).
- **По умолчанию:** смонтированный `/var/run/docker.sock`. Это фактически root на хосте; монтирование `:ro` не защищает.
- **Удалённый вариант** (разработка, будущие кластеры): `tcp://manager:2376` только с mTLS, ключи — из docker secrets. TCP 2375 без TLS не поддерживаем.
- Socket-proxy не даёт серьёзной защиты: нам всё равно нужны create/update сервисов, а этого достаточно для захвата хоста.
- Версия API согласуется клиентом (`/_ping`), минимальную поддерживаемую версию Engine фиксируем на этапе 0.

### 3.2. Особенности, влияющие на дизайн

- **Стек — не объект API**, а метка `com.docker.stack.namespace`. Inventory группирует по ней.
- **Обновление сервиса** требует текущий `Version.Index`. При конфликте: перечитать spec, заново применить только своё изменение, повторить (до 3 раз).
- **События** (`/events`) не сообщают о смене состояния задач на других нодах. Поэтому: события сервисов и нод + опрос `/tasks` каждые 5 с + полная сверка раз в минуту и после обрыва потока.
- **Логи** берём через `/services/{id}/logs` с менеджера.
- **Exec и статистика контейнеров** локальны для ноды — без агента недоступны. Exec в MVP нет, статистика идёт из Prometheus.
- **Secrets/configs** неизменяемы, значения secrets прочитать нельзя. Изменение = новый объект с суффиксом-хэшем и переключение сервиса на него.

### 3.3. Источник правды

| Данные | Где |
|---|---|
| Что сейчас работает: сервисы, spec, задачи, ноды, сети | **Swarm** |
| Пользователи, токены, аудит | SQLite |
| Исходники стеков (compose + переменные), ревизии, деплои | SQLite |
| Политики и история масштабирования | SQLite |

Состояние Swarm в БД не копируем. Изменения в обход SwarmPilot (`docker` CLI) допустимы: при деплое сохраняем версии сервисов и по их расхождению показываем **drift**. Автоматически не «чиним».

## 4. Деплой

Разбор и конвертация compose — пакетами `docker/cli` (`cli/compose/loader`, `convert`), теми же, что у `docker stack deploy`; клиент — `moby/moby/client`. CLI из контейнера не вызываем.

Ограничения:
- формат — тот, что понимает `docker stack deploy` (legacy compose v3), а не вся Compose Specification;
- `build` — ошибка валидации; прочие игнорируемые Swarm ключи — предупреждения в плане;
- файлов клиента на сервере нет: `env_file` не поддерживаем (переменные передаются в запросе), `configs`/`secrets` — `external` или файлы, приложенные к запросу;
- пакеты `docker/cli` не обещают стабильный API — версию пиним и покрываем golden-тестами.

```mermaid
sequenceDiagram
    participant C as UI / CI
    participant A as API
    participant D as Deployer
    participant DB as SQLite
    participant S as Swarm
    C->>A: POST /stacks/{name}/deployments
    A->>A: права, валидация compose
    A->>DB: ревизия + deployment (pending)
    A-->>C: 202, deployment id
    D->>DB: взять deployment (один активный на стек)
    D->>S: прочитать текущие ресурсы стека
    D->>D: план create / update / remove
    D->>S: networks, secrets, configs
    D->>S: create / update services
    loop до сходимости или таймаута
        D->>S: UpdateStatus и tasks
        D-->>C: прогресс (SSE)
    end
    D->>DB: succeeded / failed
```

Правила:
- `?dryRun=true` возвращает план и diff без изменений.
- Успех: у каждого сервиса нужное число задач `running` и обновление завершено. Таймаут по умолчанию 10 мин.
- Деплой **не атомарен** между сервисами. При ошибке — статус `failed` и предложение откатиться; откат сервиса внутри Swarm задаётся `update_config.failure_action: rollback`.
- **Откат стека = новый деплой старой ревизии.** `rollback=previous` из Swarm не используем: после любого масштабирования «предыдущий spec» отличается только числом реплик.
- Удаление отсутствующих в файле сервисов (`prune`) — только по явному флагу.
- Если на сервисе включена политика, деплой сохраняет текущее число реплик (в пределах min/max), а не берёт из файла.
- Образы фиксируются по digest. Доступы к приватным registry хранятся зашифрованными.
- Незавершённые после рестарта деплои помечаются `interrupted`; повторный запуск безопасен.
- Стек, созданный не через SwarmPilot, виден и управляем (масштаб, рестарт, удаление). Чтобы деплоить его через нас, нужно загрузить compose-файл.

## 5. Автомасштабирование

Только сервисы в режиме `replicated`. Метрики — из Prometheus.

### 5.1. Формат политики

```yaml
service: shop_api
enabled: true
mode: enforce            # enforce | dry-run (только пишет решения)
min: 2
max: 10
interval: 30s
metrics:
  - name: cpu
    template: cpu_percent_of_limit   # встроенный шаблон
    perReplica: true
    scaleUp:   { threshold: 70, for: 2m }
    scaleDown: { threshold: 30, for: 10m }
  - name: queue
    query: 'sum(rabbitmq_queue_messages_ready{queue="orders"})'   # свой PromQL
    scaleUp:   { threshold: 500, for: 1m }
    scaleDown: { threshold: 50,  for: 10m }
scaleUp:   { step: 2, cooldown: 3m }
scaleDown: { step: 1, cooldown: 10m }
onMissingData: { action: hold }      # hold | setReplicas (+ replicas, after)
```

Запрос обязан вернуть ровно одно значение; пустой ответ, несколько рядов, `NaN`, `Inf`, ошибка — это «нет данных».

Шаблон CPU (требует `resources.limits.cpus`; без лимита политика не сохраняется):

```promql
100 *
sum(rate(container_cpu_usage_seconds_total{container_label_com_docker_swarm_service_name="$service"}[2m]))
/
sum(container_spec_cpu_quota{container_label_com_docker_swarm_service_name="$service"}
  / container_spec_cpu_period{container_label_com_docker_swarm_service_name="$service"})
```

Аналогично `memory_percent_of_limit` по `container_memory_working_set_bytes`.

### 5.2. Алгоритм

```mermaid
flowchart TD
    T[Тик политики] --> B{Идёт деплой или rolling update, или replicas = 0?}
    B -->|да| H[Ничего не делать]
    B -->|нет| L{Реплики вне min..max?}
    L -->|да| FIX[Привести к границе]
    L -->|нет| Q[Запросить метрики]
    Q --> UP{Любая выше порога up дольше for?}
    UP -->|да| P{Есть pending-задачи, max или cooldown up?}
    P -->|да| H
    P -->|нет| INC[+step, не больше max]
    UP -->|нет| NODATA{Есть метрика без данных?}
    NODATA -->|да| MD[onMissingData]
    NODATA -->|нет| DOWN{Все ниже порога down дольше for?}
    DOWN -->|нет| H
    DOWN -->|да| CD{cooldown, min или прогноз выше порога up?}
    CD -->|да| H
    CD -->|нет| DEC[-step, не меньше min]
```

- **Вверх** — по любой метрике, **вниз** — только если согласны все.
- **Cooldown** считается от последнего изменения реплик (для down — в любую сторону). Хранится в БД и переживает рестарт.
- Таймеры `for` — в памяти, после рестарта начинаются заново (безопасная сторона).
- **Против «пилы»:** порог down < порога up; для `perReplica` уменьшаем, только если `value * N / (N - step) < up`.
- **Пропажа метрик:** по умолчанию держим текущее число, сбрасываем таймеры, через 3 тика — предупреждение в UI. `setReplicas` — по явной настройке, только в пределах min..max.
- **Неполные данные** (для шаблонов): если метрики есть не по всем running-репликам (лежит cAdvisor на ноде), вниз не масштабируем.
- **Ручной scale** при активной политике — `409`; нужно явно поставить политику на паузу (`pausePolicy=true`).
- Изменение — обычный service update только поля `Replicas`, через общую блокировку сервиса.
- Каждое решение с изменением (и каждый отказ по cooldown/max/pending, без повторов подряд) пишется в `scaling_events` со значениями метрик.

```mermaid
sequenceDiagram
    participant AS as Autoscaler
    participant P as Prometheus
    participant G as Swarm gateway
    participant S as Swarm
    participant DB as SQLite
    AS->>DB: активные политики
    AS->>P: PromQL
    P-->>AS: значения
    AS->>AS: решение
    AS->>G: scale(service, N)
    G->>S: inspect (spec, version)
    G->>S: update (Replicas = N)
    alt конфликт версии
        G->>S: перечитать и повторить
    end
    AS->>DB: scaling_event
```

## 6. Модель данных

```mermaid
erDiagram
    clusters ||--o{ stacks : has
    clusters ||--o{ scaling_policies : has
    stacks ||--o{ stack_revisions : has
    stack_revisions ||--o{ deployments : deployed_by
    scaling_policies ||--o{ scaling_events : produces
    users ||--o{ sessions : has
    users ||--o{ api_tokens : owns
    users ||--o{ audit_log : acts
```

| Таблица | Основные поля |
|---|---|
| `clusters` | id, name, endpoint, tls_ref |
| `users` | id, login, password_hash, role, disabled |
| `sessions` | id_hash, user_id, expires_at |
| `api_tokens` | id, user_id, name, token_hash, role, expires_at, last_used_at |
| `stacks` | id, cluster_id, name, current_revision_id |
| `stack_revisions` | id, stack_id, number, compose, env_encrypted, files_encrypted, author_id, created_at |
| `deployments` | id, revision_id, status, plan_json, error, prune, started_at, finished_at |
| `registries` | id, host, username, secret_encrypted |
| `scaling_policies` | id, cluster_id, service_name, spec_json, enabled, paused_until, version |
| `scaling_events` | id, policy_id, from, to, reason, values_json, created_at |
| `audit_log` | id, user_id, token_id, action, target, result, ip, created_at |

Политика привязана к имени сервиса, а не к ID: переживает пересоздание стека.

## 7. API, аутентификация, роли

REST, префикс `/api/v1`, спецификация OpenAPI (spec-first), ошибки — `application/problem+json`, живые обновления — SSE.

| Метод и путь | Назначение | Роль |
|---|---|---|
| `POST /auth/login`, `POST /auth/logout`, `GET /auth/me` | сессия | все |
| `GET /cluster`, `GET /nodes`, `GET /nodes/{id}` | кластер и ноды | viewer |
| `PATCH /nodes/{id}` | availability, labels | admin |
| `GET /stacks`, `GET /stacks/{name}` | стеки | viewer |
| `GET /stacks/{name}/revisions` | ревизии (без секретных значений) | deployer |
| `POST /stacks/{name}/deployments` | деплой / dry-run | deployer |
| `POST /stacks/{name}/rollback` | деплой выбранной ревизии | deployer |
| `DELETE /stacks/{name}` | удалить стек | deployer |
| `GET /deployments/{id}` | статус | viewer |
| `GET /services`, `GET /services/{id}`, `GET /services/{id}/tasks` | состояние | viewer |
| `GET /services/{id}/logs` | логи | deployer |
| `POST /services/{id}/scale`, `POST /services/{id}/restart` | операции | deployer |
| `PATCH /services/{id}` | образ, env, ресурсы | deployer |
| `GET /services/{id}/policy`, `GET .../policy/events` | политика | viewer |
| `PUT` / `DELETE /services/{id}/policy`, `POST .../policy/test` | настройка и пробный запрос | deployer |
| `GET /networks`, `/volumes`, `/secrets`, `/configs` | списки (без значений) | viewer |
| `/users`, `/registries`, `/audit` | администрирование | admin |
| `GET/POST/DELETE /tokens` | свои API-токены | все |
| `GET /events` | SSE | viewer |
| `GET /healthz`, `/readyz`, `/metrics` | служебные | без роли, см. §8 |

`PATCH` сервиса из управляемого стека помечает drift: следующий деплой перезапишет изменение.

- **UI:** cookie-сессия (`HttpOnly`, `Secure`, `SameSite=Strict`) + CSRF-токен.
- **CI:** `Authorization: Bearer sp_...`; токен показывается один раз, в БД только хэш; роль не выше роли владельца.
- Пароли — argon2id, ограничение частоты логина.
- Первый admin — пароль из docker secret при пустой БД.

**Роли:** `viewer` — только чтение, значения env замаскированы; `deployer` — деплой, масштаб, политики; `admin` — всё, включая пользователей, registry и ноды.

⚠️ `deployer` может смонтировать путь хоста и получить root. Это доверенная роль. Запрет bind-mount / опасных capabilities — настройка на этапе 2.

### UI — экраны

| Экран | Содержимое |
|---|---|
| Вход | логин и пароль |
| Dashboard | здоровье кластера, проблемные сервисы, последние деплои и масштабирования |
| Ноды | список, роль, availability, labels, ресурсы |
| Стеки | список, статус, managed / external, drift |
| Стек | сервисы, редактор compose и переменных, план/diff, ревизии, откат |
| Деплой | прогресс и ошибки по сервисам |
| Сервис | параметры, задачи, логи, масштаб, рестарт |
| Автомасштабирование (вкладка сервиса) | редактор политики, график метрики с порогами, dry-run, история решений |
| Ресурсы | сети, volumes, secrets, configs |
| Администрирование | пользователи, токены, registry, аудит |

## 8. Безопасность

- TLS обязателен: reverse proxy в swarm или встроенный (сертификат из secrets).
- Сеть: UI/API — только из доверенной сети/VPN. `/metrics` — на отдельном внутреннем порту.
- Секреты в БД (env, файлы, registry) — AES-256-GCM, ключ из docker secret. Без ключа бэкап БД бесполезен для восстановления секретов, поэтому ключ хранится отдельно и тоже бэкапится.
- Значения секретов не пишутся в логи, аудит, планы и diff.
- Свой стек SwarmPilot защищён: нельзя удалить или отмасштабировать из самого SwarmPilot.
- PromQL могут задавать только `deployer`/`admin`; адрес Prometheus — только из конфигурации сервера (не из запроса), с таймаутом и лимитом ответа.
- CSP, запрет встраивания во frame.

## 9. Отказоустойчивость

- Падение SwarmPilot **не влияет на работающие сервисы**: недоступны UI, деплой и автомасштабирование.
- Одна реплика: SQLite и один автоскейлер. Swarm перезапускает её при сбое.
- Volume локален ноде, поэтому SwarmPilot прибит к менеджеру меткой. Потеря этой ноды = восстановление из бэкапа на другом менеджере (вручную).
- Бэкап: ежедневный `VACUUM INTO` в отдельный каталог; вынос за пределы ноды — обязателен, настраивается оператором.
- Prometheus недоступен → `onMissingData`. Docker API недоступен → UI показывает устаревшие данные с отметкой, операции отклоняются.
- Нет кворума менеджеров → изменения в Swarm невозможны; показываем это явно.
- Позже (HA): PostgreSQL + выбор лидера для автоскейлера и деплоера.

## 10. Развёртывание SwarmPilot

```yaml
version: "3.8"
services:
  swarmpilot:
    image: ghcr.io/OWNER/swarmpilot:0.1.0   # registry — открытый вопрос
    ports: ["8443:8443"]
    environment:
      SP_PROMETHEUS_URL: http://prometheus:9090
      SP_ADMIN_PASSWORD_FILE: /run/secrets/sp_admin_password
      SP_MASTER_KEY_FILE: /run/secrets/sp_master_key
      SP_TLS_CERT_FILE: /run/secrets/sp_tls_cert
      SP_TLS_KEY_FILE: /run/secrets/sp_tls_key
    secrets: [sp_admin_password, sp_master_key, sp_tls_cert, sp_tls_key]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - data:/var/lib/swarmpilot
    networks: [monitoring]
    deploy:
      replicas: 1
      update_config: { order: stop-first, failure_action: rollback }
      placement:
        constraints:
          - node.role == manager
          - node.labels.swarmpilot.data == true
volumes:
  data:
networks:
  monitoring:
    external: true
secrets:
  sp_admin_password: { external: true }
  sp_master_key: { external: true }
  sp_tls_cert: { external: true }
  sp_tls_key: { external: true }
```

Мониторинг — отдельный опциональный стек `deploy/monitoring.yml` (Prometheus + cAdvisor и node-exporter в режиме `global`). Можно подключить существующий Prometheus. Overlay-сеть `monitoring` (external) создаётся заранее; метка ноды: `docker node update --label-add swarmpilot.data=true <node>`.

## 11. Стек технологий

| Выбор | Почему | Отвергнуто |
|---|---|---|
| Go | официальные клиент Docker и код конвертации compose, один статический бинарник | Python, Node — пришлось бы повторять семантику `stack deploy` |
| `net/http` + chi, oapi-codegen | мало магии, контракт из OpenAPI | тяжёлые фреймворки; gRPC — не нужен браузеру и CI |
| SQLite (`modernc.org/sqlite`, без CGO), sqlc, goose | ноль внешних зависимостей | PostgreSQL — лишний сервис для MVP; etcd |
| React + TypeScript + Vite, TanStack Query | распространённость, удобная работа с серверным состоянием | Vue, Svelte — без преимуществ для команды; HTMX — слабоват для редактора и графиков |
| SSE | поток только сервер → клиент | WebSocket |
| Prometheus | готовая история и PromQL | собственный сбор метрик через агентов |
| Свой автоскейлер | прямая связь с деплоем и UI | внешние скрипты-автоскейлеры для Swarm; Kubernetes — вне задачи |

## 12. Структура репозитория

```text
cmd/swarmpilot/        main
internal/
  api/  auth/  inventory/  deployer/  autoscaler/  metrics/  swarm/  store/
api/openapi.yaml
migrations/
web/                   React SPA
deploy/                swarmpilot.yml, monitoring.yml
test/                  интеграционные тесты на swarm (dind)
docs/
Dockerfile
Makefile
```

Тесты: unit для алгоритма масштабирования (фейковые часы и метрики), golden для конвертации compose, интеграционные на настоящем swarm в dind.

## 13. Этапы

| Этап | Содержимое | Критерий готовности |
|---|---|---|
| 0. Каркас и проверки | репо, CI, dind-swarm; прототип конвертации compose; проверка меток cAdvisor на целевой версии Docker | прототип деплоит тестовый стек |
| 1. MVP: наблюдение | auth, роли, ноды/стеки/сервисы/задачи/логи, scale и restart | UI показывает живой кластер |
| 2. MVP: деплой | API и UI деплоя, ревизии, откат, токены, registry, аудит | деплой из CI одним запросом |
| 3. MVP: автомасштабирование | политики, dry-run, история, графики | сервис растёт и сжимается под нагрузкой без «пилы» |
| Далее | уведомления, webhooks, расписания, права по стекам, OIDC, HA, несколько кластеров, агент на нодах | |

**Риски:** метки контейнеров в cAdvisor зависят от версии Docker и хранилища образов (проверить на этапе 0); стабильность пакетов `docker/cli`.

## 14. Открытые вопросы к PO

1. Один кластер точно? Если скоро нужно несколько — как до них добираться (mTLS, агент)?
2. Какая версия Docker Engine на целевых нодах? Есть ли уже Prometheus?
3. Нужны ли права на уровне отдельных стеков или команд? SSO/LDAP/OIDC?
4. Допустим ли простой самого SwarmPilot при падении ноды (ручное восстановление)?
5. Нужна ли полная Compose Specification или хватит формата `docker stack deploy`?
6. Приватные registry: какие?
7. Нужны ли уведомления о деплоях и масштабировании в MVP (Telegram, Slack, email)?
8. Нужно ли масштабировать ноды (а не только реплики)?
9. Где публикуем образы SwarmPilot и каким CI пользуемся?
