#!/usr/bin/env bash
# End-to-end test on a real Linux host with systemd and Docker: GitHub's Ubuntu runners (apt), and
# Debian (apt), Fedora and Rocky Linux (dnf) in containers with systemd, see scripts/distro.
# It breaks the host the way a careless agent would, then checks that hostundo sees every change,
# never prints a secret, and puts everything back. It also checks the failure cases a recovery tool
# must survive: a full disk, a restore that stopped half way, a restore killed with kill -9, the
# host changing while the plan is on screen, two restores at once, restoring twice, undoing a
# restore, keeping some changes (-skip), tampered stored content, and deleting old snapshots.
#
# Usage: sudo scripts/integration-test.sh ./hostundo
# Only run it on a throwaway machine: it creates and breaks a service, a container and a mount.
set -euo pipefail

BIN=$(realpath "${1:?usage: integration-test.sh path/to/hostundo}")
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 2; }
fail() { echo "FAIL: $*" >&2; exit 1; }
mentions() { grep -qF -- "$1" <<<"$2"; }
STORE=/var/lib/hostundo
SECRET=s3cr3t-value-$$
PKG=/usr/bin/tree # a small package on every tested distribution; the test removes it and restores it
if command -v dnf >/dev/null; then
	pkg_install() { dnf -y -q install "$@"; }
	pkg_remove() { dnf -y -q remove "$@"; }
else
	export DEBIAN_FRONTEND=noninteractive
	pkg_install() { apt-get -qq update && apt-get -y -qq install "$@"; }
	pkg_remove() { apt-get -y -qq remove "$@"; }
fi
pkg_gone() { grep -qE '^ +- tree[. ]' <<<"$1"; } # rpm keys are name.arch, dpkg keys just the name

echo "== set up a service, a container, a config file, a mount and a package"
pkg_install tree >/dev/null
[ -x "$PKG" ] || fail "could not install the test package"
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

echo "== a full disk fails the snapshot; nothing half-written is kept"
mkdir -p "$STORE"
chmod 700 "$STORE"
mount -t tmpfs -o size=512k,mode=0700 tmpfs "$STORE"
set +e
full=$("$BIN" snap -label full 2>&1)
code=$?
set -e
echo "$full"
listed=$("$BIN" list)
leftovers=$(ls -A "$STORE/tmp")
umount "$STORE"
[ "$code" = 2 ] || fail "snapshot on a full disk should fail with exit 2 (got $code)"
mentions "prune -keep" "$full" || fail "a full disk should be refused at once, pointing at prune: $full"
mentions "No snapshots yet" "$listed" || fail "a failed snapshot was kept: $listed"
[ -z "$leftovers" ] || fail "temporary files left after a failed snapshot"

sync # let the setup's Docker pull and mkfs reach the disk, so this times hostundo, not them
start=$SECONDS
"$BIN" snap -label before-agent
echo "snapshot took $((SECONDS - start))s"
# reading a cold /etc on a CI disk takes 5-20s; this only catches a hang or a gross slowdown
[ $((SECONDS - start)) -le 60 ] || fail "snapshot took longer than 60 seconds"
SNAP=$("$BIN" list | awk '/before-agent/ {print $1}')

echo "== guard: quiet before any change, then reports each change once"
set +e
g0=$("$BIN" guard 2>&1)
set -e
if mentions hu- "$g0"; then fail "guard reported a change before anything changed: $g0"; fi
systemctl disable --now hu-demo.service
set +e
g1=$("$BIN" guard 2>&1)
code=$?
set -e
echo "$g1"
[ "$code" = 2 ] || fail "guard should exit 2 after a change (got $code)"
mentions hu-demo.service "$g1" || fail "guard did not report the stopped service"
set +e
g2=$("$BIN" guard 2>&1)
set -e
if mentions hu-demo.service "$g2"; then fail "guard reported the same change twice"; fi

echo "== break the rest of the host (what the agent in openai/codex#59060 did, in miniature)"
docker rm -f hu-web >/dev/null
echo "listen 8080; # agent was here" > /etc/hu-demo/app.conf
chmod 666 /etc/hu-demo/app.conf
touch /etc/hu-demo/agent-leftover.conf
umount /mnt/hu-data
pkg_remove tree >/dev/null
set +e
g3=$("$BIN" guard 2>&1)
set -e
echo "$g3"
for want in hu-web /etc/hu-demo/app.conf /mnt/hu-data; do
	mentions "$want" "$g3" || fail "guard did not report $want"
done
pkg_gone "$g3" || fail "guard did not report the removed package"
if mentions hu-demo.service "$g3"; then fail "guard repeated an old change"; fi

echo "== diff"
set +e
out=$("$BIN" diff)
code=$?
set -e
echo "$out"
[ "$code" = 1 ] || fail "diff should exit 1 when something changed (got $code)"
for want in hu-demo.service hu-web /etc/hu-demo/app.conf /etc/hu-demo/agent-leftover.conf /mnt/hu-data; do
	mentions "$want" "$out" || fail "diff did not mention $want"
done
pkg_gone "$out" || fail "diff did not mention the removed package"
json=$("$BIN" diff -json || true)
plan=$("$BIN" restore)
echo "$plan"
if mentions "$SECRET" "$out$json$plan$g1$g2$g3"; then
	fail "a secret value was printed"
fi

echo "== restore only the safe steps (a restore that stopped half way)"
set +e
partial=$("$BIN" restore -apply -yes -safe-only)
code=$?
set -e
echo "$partial"
[ "$code" = 1 ] || fail "a restore that leaves differences must exit 1 (got $code)"
mentions "Not everything is back" "$partial" || fail "the remaining differences were not called out"
systemctl is-active --quiet hu-demo.service || fail "safe step did not restart the service"
if docker inspect hu-web >/dev/null 2>&1; then fail "-safe-only ran a review step"; fi
if [ -e "$PKG" ]; then fail "-safe-only ran a review step (package)"; fi

echo "== a second writer is refused while another one runs"
flock -o "$STORE/lock" sleep 60 &
locker=$!
sleep 1
set +e
busy=$("$BIN" restore -apply -yes 2>&1)
code=$?
set -e
kill "$locker"
wait "$locker" 2>/dev/null || true
if [ "$code" != 2 ] || ! mentions "another hostundo" "$busy"; then fail "concurrent restore was not refused: $busy"; fi
if docker inspect hu-web >/dev/null 2>&1; then fail "the refused restore changed the host"; fi

echo "== a change made while the plan is on screen stops the restore"
fifo=$(mktemp -u)
mkfifo "$fifo"
"$BIN" restore -apply <"$fifo" >"$fifo.out" 2>&1 &
pid=$!
exec 3>"$fifo"
SECONDS=0
until grep -q "Type 'yes'" "$fifo.out"; do
	[ "$SECONDS" -lt 120 ] || fail "restore never asked for confirmation"
	sleep 0.2
done
touch /etc/hu-demo/late.conf
echo yes >&3
exec 3>&-
set +e
wait "$pid"
code=$?
set -e
cat "$fifo.out"
if [ "$code" != 2 ] || ! mentions "changed while the plan was on screen" "$(cat "$fifo.out")"; then
	fail "a stale plan was run (exit $code)"
fi
[ -e /etc/hu-demo/late.conf ] || fail "the stale plan changed the host"
if docker inspect hu-web >/dev/null 2>&1; then fail "the stale plan changed the host"; fi
rm -f "$fifo" "$fifo.out" /etc/hu-demo/late.conf

echo "== a restore killed half way (kill -9) is reported, and running it again finishes it"
JOURNAL=$STORE/state/restore-journal
setsid "$BIN" restore -apply -yes >/dev/null 2>&1 &
pid=$!
SECONDS=0
until [ -e "$JOURNAL" ]; do [ "$SECONDS" -lt 120 ] || fail "restore never started"; done
kill -9 -- "-$pid" 2>/dev/null || kill -9 "$pid"
wait "$pid" 2>/dev/null || true
warn=$("$BIN" list 2>&1 >/dev/null)
echo "$warn"
mentions "did not finish" "$warn" || fail "the killed restore was not reported"
mentions "restore -apply $SNAP" "$warn" || fail "no command to finish the killed restore"
# The state from before the killed restore, which "undo the restore" below goes back to.
UNDO=$(grep -oE '[0-9]{8}T[0-9]{6}\.[0-9]{3}Z-auto-before-restore' <<<"$warn" | head -1)
[ -n "$UNDO" ] || fail "no snapshot to undo the killed restore with"

echo "== finish the restore, confirming by hand (no SNAP given: automatic snapshots are skipped)"
set +e
out=$(echo yes | "$BIN" restore -apply)
code=$?
set -e
echo "$out"
[ "$code" = 0 ] || fail "finishing the killed restore exited $code"
mentions "Saved the current state as" "$out" || fail "restore did not save the state it started from"
[ ! -e "$JOURNAL" ] || fail "a finished restore left its journal"
[ -z "$("$BIN" list 2>&1 >/dev/null)" ] || fail "a finished restore is still reported as unfinished"

check_restored() {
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
	[ -x "$PKG" ] || fail "removed package not installed again"
	[ "$(cat /mnt/hu-data/file)" = precious ] || fail "mounted data not readable"
	[ "$(stat -c %a "$STORE")" = 700 ] || fail "store is not private"
	[ -z "$(ls -A "$STORE/tmp")" ] || fail "temporary files (env files) left in the store"
	set +e
	left=$("$BIN" diff "$SNAP")
	set -e
	for k in hu-demo.service hu-web /etc/hu-demo /mnt/hu-data; do
		if mentions "$k" "$left"; then fail "still differs after restore: $k"; fi
	done
}
echo "== check"
check_restored

echo "== restoring again has nothing left to do"
again=$("$BIN" restore "$SNAP")
echo "$again"
if mentions hu- "$again" || grep -qE '(install|remove) .*tree' <<<"$again"; then
	fail "a second restore would change things again"
fi

echo "== undo the restore itself with the snapshot it saved, then restore again"
"$BIN" restore -apply -yes "$UNDO"
if docker inspect hu-web >/dev/null 2>&1; then fail "undoing the restore did not remove the container again"; fi
if mountpoint -q /mnt/hu-data; then fail "undoing the restore did not unmount again"; fi
[ -e /etc/hu-demo/agent-leftover.conf ] || fail "undoing the restore did not bring back the leftover file"
if [ -e "$PKG" ]; then fail "undoing the restore did not remove the package again"; fi

echo "== -skip keeps a change (say, one an administrator made on purpose) and restores the rest"
# Its published port stays gone too, so that is kept as well; then nothing else differs (exit 0).
kept=$("$BIN" restore -apply -yes -skip docker:hu-web -skip ports "$SNAP")
echo "$kept"
mentions "Left as they are, as asked (-only/-skip)" "$kept" || fail "-skip did not report what it kept"
if docker inspect hu-web >/dev/null 2>&1; then fail "-skip restored the container anyway"; fi
mountpoint -q /mnt/hu-data || fail "-skip did not restore the rest"
"$BIN" restore -apply -yes "$SNAP"
check_restored

echo "== tampered stored content is refused, never written to the host"
blob=$STORE/blobs/$(printf 'listen 80;\n' | sha256sum | cut -d' ' -f1)
[ -f "$blob" ] || fail "stored content of app.conf not found"
echo "listen 6666; # tampered" > "$blob"
echo "listen 9;" > /etc/hu-demo/app.conf
set +e
tampered=$("$BIN" restore -apply -yes "$SNAP" 2>&1)
code=$?
set -e
echo "$tampered"
[ "$code" = 1 ] || fail "restore should report the failed step (got $code)"
mentions "tampered" "$tampered" || fail "tampering was not explained"
[ "$(cat /etc/hu-demo/app.conf)" = "listen 9;" ] || fail "tampered content was written to the host"

echo "== prune keeps the newest snapshot you took and only the contents it needs"
"$BIN" snap -label after-test
blobs_before=$(find "$STORE/blobs" -type f | wc -l)
"$BIN" prune -keep 1 -yes
kept=$("$BIN" list)
echo "$kept"
if [ "$(wc -l <<<"$kept")" != 1 ] || ! mentions after-test "$kept"; then fail "prune -keep 1 did not keep exactly the newest snapshot"; fi
[ "$(find "$STORE/blobs" -type f | wc -l)" -lt "$blobs_before" ] || fail "prune deleted no unneeded content"
[ ! -e "$blob" ] || fail "prune kept content no snapshot needs"
"$BIN" restore >/dev/null || fail "the kept snapshot is not usable after prune"

echo "PASS"
