#!/bin/sh
# Compares our conversion with "docker stack deploy" on the given Engine versions.
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
c=swarmpilot-parity
trap 'docker rm -fv $c >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
CGO_ENABLED=0 go test -c -tags stand -o "$tmp/parity.test" ./internal/compose

for v in "${@:-25 28 29}"; do
    for engine in $v; do
        docker rm -fv $c >/dev/null 2>&1 || true
        docker run -d --privileged --name $c -e DOCKER_TLS_CERTDIR= \
            -e DOCKER_INSECURE_NO_IPTABLES_RAW=1 "docker:$engine-dind" >/dev/null
        i=0
        until docker exec $c docker info >/dev/null 2>&1; do
            i=$((i + 1)); [ $i -lt 60 ] || { docker logs $c | tail -20; exit 1; }; sleep 1
        done
        docker exec $c docker swarm init --advertise-addr eth0 >/dev/null
        docker exec $c mkdir -p /parity
        docker cp "$tmp/parity.test" $c:/parity/
        docker cp internal/compose/testdata $c:/parity/
        echo "Engine $(docker exec $c docker version -f '{{.Server.Version}}'):"
        docker exec -w /parity $c ./parity.test -test.run TestParity
    done
done
