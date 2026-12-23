#!/bin/sh
# Deploys through the manager of a running stand (make stand-up).
set -eu
cd "$(dirname "$0")/../deploy/stand"
url="http://127.0.0.1:${SP_STAND_PORT:-18080}/api/v1"
auth="Authorization: Bearer sp_stand_dev"
run=$(date +%s)

# deploy <cluster> <key> <version>: prints "<http code> <body>"
deploy() {
    compose="version: '3.8'\nservices:\n  app:\n    image: alpine:3.20\n    command: [sleep, infinity]\n    stop_grace_period: 1s\n    environment: ['V=\${V}']\n    networks: [h]\n    healthcheck: {test: [CMD, 'true'], interval: 10s}\n    deploy: {replicas: 1, labels: {swarmctl.enabled: 'false'}}\nnetworks:\n  h: {external: true, name: host}\n"
    curl -sS -o /tmp/sp-e2e -w '%{http_code} ' -H "$auth" -H "Idempotency-Key: $2" \
        -d "{\"compose\":\"$compose\",\"env\":{\"V\":\"$3\"}}" "$url/clusters/$1/stacks/e2e/deployments"
    cat /tmp/sp-e2e
}
id_of() { echo "$1" | sed 's/.*"id":"\([^"]*\)".*/\1/'; }
get() { curl -sS -H "$auth" "$url/deployments/$1?wait=${2:-0s}"; }
final() {
    for _ in 1 2 3 4 5; do
        r=$(get "$1" 60s)
        case $r in *'"succeeded"'*) echo "  $r"; return ;; *'"failed"'* | *'"expired"'*) break ;; esac
    done
    echo "FAIL: $r"; exit 1
}
expect() { case $1 in "$2 "*) ;; *) echo "FAIL: want $2, got $1"; exit 1 ;; esac; }
tasks() { docker compose exec -T "$1" docker service ps -q --no-trunc e2e_app | sort | tr '\n' ' '; }
net() { docker network "$1" swarmpilot-stand_default "$(docker compose ps -q swarm-a)"; }
trap 'net connect >/dev/null 2>&1 || true' EXIT

for c in a b; do
    echo "== deploy to cluster-$c"
    r=$(deploy "cluster-$c" "$run-1" 1); expect "$r" 202; final "$(id_of "$r")"
done

echo "== repeat: same key, then new key"
first=$(id_of "$(deploy cluster-a "$run-1" 1)"); before=$(tasks swarm-a)
[ "$first" = "$(id_of "$r")" ] && { echo "FAIL: ids of two clusters match"; exit 1; }
[ "$first" = "$(id_of "$(deploy cluster-a "$run-1" 1)")" ] || { echo "FAIL: repeat made a new deployment"; exit 1; }
r=$(deploy cluster-a "$run-2" 1); expect "$r" 202; final "$(id_of "$r")"
[ "$before" = "$(tasks swarm-a)" ] || { echo "FAIL: tasks were recreated"; exit 1; }
echo "  tasks unchanged"

echo "== link cut while deploying"
r=$(deploy cluster-a "$run-3" 2); expect "$r" 202; id=$(id_of "$r")
sleep 3; net disconnect; sleep 35
r=$(get "$id"); case $r in *'"unknown"'*) echo "  $r" ;; *) echo "FAIL: want unknown, got $r"; exit 1 ;; esac
r=$(deploy cluster-a "$run-4" 3); expect "$r" 503; echo "  new deploy: $r"
r=$(deploy cluster-b "$run-4" 3); expect "$r" 202; final "$(id_of "$r")"
net connect
final "$id"
echo "E2E PASS"
