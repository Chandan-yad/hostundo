# Rocky Linux (RHEL rebuild) with systemd as PID 1 and Docker, for scripts/integration-test.sh
# (see scripts/distro/run-integration.sh). RHEL ships Podman, not Docker, so Docker comes from
# Docker's own signed repository, as on a real RHEL server. Pinned by digest; Dependabot proposes updates.
FROM rockylinux/rockylinux:10@sha256:d24beedc58f79b9e0e9289fedaa4fcbcbe692b1438883a86f177fd7c51053ca8
RUN dnf -y install dnf-plugins-core \
 && dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo \
 && dnf -y install systemd docker-ce docker-ce-cli containerd.io e2fsprogs util-linux procps-ng iproute \
 && dnf clean all \
 && systemctl enable docker.service \
 # a container has no console: getty keeps restarting there and then fails at random
 && systemctl mask getty@tty1.service console-getty.service
STOPSIGNAL SIGRTMIN+3
CMD ["/usr/sbin/init"]
