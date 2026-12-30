# Amazon Linux 2023 with systemd as PID 1 and Docker, for scripts/integration-test.sh
# (see scripts/distro/run-integration.sh). Pinned by digest; Dependabot proposes updates.
FROM amazonlinux:2023@sha256:e07470f44106801bb05869f234fb902712e1aaf5dc6c55d57bfe0c098caab92c
RUN dnf -y install systemd docker e2fsprogs util-linux procps-ng iproute findutils \
 && dnf clean all \
 && systemctl enable docker.service \
 # a container has no console: getty keeps restarting there and then fails at random
 && systemctl mask getty@tty1.service console-getty.service
STOPSIGNAL SIGRTMIN+3
CMD ["/usr/sbin/init"]
