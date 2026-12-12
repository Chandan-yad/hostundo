#!/usr/bin/env bash
# Runs scripts/integration-test.sh inside a Fedora container with systemd as PID 1 and Docker.
# Usage: scripts/fedora/run-integration.sh ./hostundo   (a Linux build of hostundo inside the repo)
# Needs Docker. The container is privileged and is removed afterwards.
set -euo pipefail
cd "$(dirname "$0")/../.."
BIN=${1:?usage: run-integration.sh ./path/to/hostundo}
NAME=hostundo-fedora

docker build -q -t "$NAME" scripts/fedora >/dev/null
cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; docker volume rm -f "$NAME-docker" "$NAME-containerd" >/dev/null 2>&1 || true; }
cleanup
trap cleanup EXIT
# Docker's storage cannot sit on the container's own overlay root, so it gets volumes.
docker run -d --name "$NAME" --privileged -v "$PWD:/src:ro" \
	-v "$NAME-docker:/var/lib/docker" -v "$NAME-containerd:/var/lib/containerd" "$NAME" >/dev/null

state=
for _ in $(seq 120); do
	state=$(docker exec "$NAME" systemctl is-system-running 2>/dev/null || true)
	case $state in running | degraded) break ;; esac
	sleep 1
done
echo "Fedora $(docker exec "$NAME" rpm -E %fedora), systemd: $state"
if ! docker exec "$NAME" systemctl is-active --quiet docker; then
	docker exec "$NAME" journalctl -u docker --no-pager | tail -30
	exit 1
fi
# Loop devices the kernel creates after the container started have no /dev node inside it.
docker exec "$NAME" sh -c 'for i in $(seq 0 63); do [ -e /dev/loop$i ] || mknod /dev/loop$i b 7 $i; done'
docker exec "$NAME" /src/scripts/integration-test.sh "/src/$BIN"
