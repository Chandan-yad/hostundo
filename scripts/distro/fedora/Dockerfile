# Fedora with systemd as PID 1 and Docker, for scripts/integration-test.sh (see scripts/distro/run-integration.sh).
# Pinned by digest; Dependabot proposes updates.
FROM fedora:45@sha256:a7d72ba2745b100a3351087472e5ee7b2450af7cf331e7673007e3817612839c
RUN dnf -y install systemd moby-engine e2fsprogs util-linux procps-ng iproute \
 && dnf clean all \
 && systemctl enable docker.service \
 # a container has no console: getty keeps restarting there and then fails at random
 && systemctl mask getty@tty1.service console-getty.service \
 && mkdir -p /etc/docker \
 && echo '{"firewall-backend": "nftables"}' > /etc/docker/daemon.json
# nftables: GitHub's runner kernels have no legacy iptables modules, which Fedora's iptables uses.
STOPSIGNAL SIGRTMIN+3
CMD ["/usr/sbin/init"]
