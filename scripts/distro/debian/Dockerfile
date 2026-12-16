# Debian with systemd as PID 1 and Docker, for scripts/integration-test.sh (see scripts/distro/run-integration.sh).
# Pinned by digest; Dependabot proposes updates.
FROM debian:13@sha256:3cda3ca472ce45507a5109c6a3907093e24d9ae67d55954c9a07a45665dafba2
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    systemd systemd-sysv docker.io docker-cli e2fsprogs util-linux procps iproute2 curl ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && systemctl enable docker.service \
 # a container has no console: getty keeps restarting there and then fails at random
 && systemctl mask getty@tty1.service console-getty.service
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
