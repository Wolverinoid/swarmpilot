#!/bin/sh
# Builds the images and brings the stand up. Safe to run again.
set -eu
cd "$(dirname "$0")"

docker build -q -t swarmpilot-agent:dev --target agent ../..
docker compose up -d --build --wait

for s in swarm-a swarm-b; do
    in_swarm() { docker compose exec -T "$s" "$@"; }
    if [ "$(in_swarm docker info -f '{{.Swarm.LocalNodeState}}')" != active ]; then
        in_swarm docker swarm init --advertise-addr eth0 >/dev/null
    fi
    docker save swarmpilot-agent:dev | in_swarm docker load -q
    docker compose exec -T -e SP_AGENT_TOKEN="spa_stand_${s#swarm-}" "$s" \
        docker stack deploy --resolve-image never -c - swarmpilot <agent.yml
    in_swarm docker service update -q --force --detach swarmpilot_agent >/dev/null
    i=0
    until [ -n "$(in_swarm docker ps -q -f health=healthy -f name=swarmpilot_agent)" ]; do
        i=$((i + 1))
        [ $i -lt 60 ] || { in_swarm docker service ps --no-trunc swarmpilot_agent; exit 1; }
        sleep 2
    done
    echo "$s: agent healthy"
done
curl -fsS "http://127.0.0.1:${SP_STAND_PORT:-18080}/healthz" >/dev/null && echo "manager: healthy"
