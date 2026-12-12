#!/usr/bin/env bash
# End-to-end test on a real Linux host with systemd and Docker (GitHub's Ubuntu runners).
# It breaks the host the way a careless agent would, then checks that hostundo sees every change,
# never prints a secret, and puts everything back.
#
# Usage: sudo scripts/integration-test.sh ./hostundo
# Only run it on a throwaway machine: it creates and breaks a service, a container and a mount.
set -euo pipefail

BIN=$(realpath "${1:?usage: integration-test.sh path/to/hostundo}")
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 2; }
fail() { echo "FAIL: $*" >&2; exit 1; }
SECRET=s3cr3t-value-$$

echo "== set up a service, a container, a config file and a mount"
cat > /etc/systemd/system/hu-demo.service <<'EOF'
[Unit]
Description=hostundo demo service
[Service]
ExecStart=/bin/sleep infinity
[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now hu-demo.service
docker run -d --name hu-web --restart unless-stopped -e "HU_SECRET=$SECRET" -p 18080:80 nginx:alpine >/dev/null
mkdir -p /etc/hu-demo
echo "listen 80;" > /etc/hu-demo/app.conf
chmod 640 /etc/hu-demo/app.conf
truncate -s 32M /var/tmp/hu-disk.img
mkfs.ext4 -q -F /var/tmp/hu-disk.img
mkdir -p /mnt/hu-data
mount -o loop /var/tmp/hu-disk.img /mnt/hu-data
echo precious > /mnt/hu-data/file

sync # let the setup's Docker pull and mkfs reach the disk, so this times hostundo, not them
start=$SECONDS
"$BIN" snap -label before-agent
echo "snapshot took $((SECONDS - start))s"
# reading a cold /etc on a CI disk takes 5-20s; this only catches a hang or a gross slowdown
[ $((SECONDS - start)) -le 60 ] || fail "snapshot took longer than 60 seconds"

echo "== break the host (what the agent in openai/codex#59060 did, in miniature)"
systemctl disable --now hu-demo.service
docker rm -f hu-web >/dev/null
echo "listen 8080; # agent was here" > /etc/hu-demo/app.conf
chmod 666 /etc/hu-demo/app.conf
touch /etc/hu-demo/agent-leftover.conf
umount /mnt/hu-data

echo "== diff"
set +e
out=$("$BIN" diff)
code=$?
set -e
echo "$out"
[ "$code" = 1 ] || fail "diff should exit 1 when something changed (got $code)"
for want in hu-demo.service hu-web /etc/hu-demo/app.conf /etc/hu-demo/agent-leftover.conf /mnt/hu-data; do
	grep -qF -- "$want" <<<"$out" || fail "diff did not mention $want"
done
json=$("$BIN" diff -json || true)
plan=$("$BIN" restore)
echo "$plan"
if grep -qF "$SECRET" <<<"$out$json$plan"; then
	fail "a secret value was printed"
fi

echo "== restore"
"$BIN" restore -apply -yes

echo "== check"
systemctl is-enabled --quiet hu-demo.service || fail "service not enabled again"
systemctl is-active --quiet hu-demo.service || fail "service not running again"
[ "$(docker inspect -f '{{.State.Running}}' hu-web)" = true ] || fail "container not running again"
env_now=$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' hu-web)
grep -qxF "HU_SECRET=$SECRET" <<<"$env_now" || fail "container environment not restored"
for _ in $(seq 30); do
	curl -fsS -o /dev/null http://127.0.0.1:18080 && break
	sleep 1
done
curl -fsS -o /dev/null http://127.0.0.1:18080 || fail "container port not published again"
[ "$(cat /etc/hu-demo/app.conf)" = "listen 80;" ] || fail "file content not restored"
[ "$(stat -c %a /etc/hu-demo/app.conf)" = 640 ] || fail "file mode not restored"
[ ! -e /etc/hu-demo/agent-leftover.conf ] || fail "file created by the agent not removed"
mountpoint -q /mnt/hu-data || fail "mount not restored"
[ "$(cat /mnt/hu-data/file)" = precious ] || fail "mounted data not readable"
[ "$(stat -c %a /var/lib/hostundo)" = 700 ] || fail "store is not private"
if [ -n "$(ls -A /var/lib/hostundo/tmp)" ]; then
	fail "temporary files (env files) left in the store"
fi

set +e
final=$("$BIN" diff)
set -e
echo "$final"
for k in hu-demo.service hu-web /etc/hu-demo /mnt/hu-data; do
	if grep -qF -- "$k" <<<"$final"; then
		fail "still differs after restore: $k"
	fi
done

echo "PASS"
