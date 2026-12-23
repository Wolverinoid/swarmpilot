# swarmpilot

Менеджер кластеров Docker Swarm. Архитектура — [docs/architecture.md](docs/architecture.md).

## Разработка

Нужно: Go 1.27+, make, Docker с плагином compose.

```sh
make check   # сборка, тесты, линт
make parity  # конвертация compose против docker stack deploy (Engine 25, 28, 29; dind)
```

## Тестовый стенд

Менеджер и два swarm (dind, Engine 28) с агентом в каждом. Нужны привилегированные контейнеры и `curl`.

```sh
make stand-up    # сборка образов и запуск; можно повторять
make stand-down  # удалить стенд
```

Менеджер: <http://127.0.0.1:18080/healthz> (порт меняется `SP_STAND_PORT`). Команда в swarm:

```sh
docker compose -f deploy/stand/compose.yml exec swarm-a docker stack services swarmpilot
```

### Ядра без VXLAN/IPVS

Overlay-сети и ingress требуют `CONFIG_VXLAN` и `CONFIG_IP_VS`. Без них стенд работает, но стеки в нём должны использовать сеть `host` (как `deploy/stand/agent.yml`).

Если `dockerd` самой машины падает на таблице iptables `raw`, запускайте его с `DOCKER_INSECURE_NO_IPTABLES_RAW=1`.
