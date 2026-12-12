# Fedora with systemd as PID 1 and Docker, so CI can run scripts/integration-test.sh on Fedora
# (rpm and dnf instead of dpkg and apt). See the integration-fedora job in .github/workflows/ci.yml.
# Pinned by digest; Dependabot proposes updates.
FROM fedora:45@sha256:a7d72ba2745b100a3351087472e5ee7b2450af7cf331e7673007e3817612839c
RUN dnf -y install systemd moby-engine e2fsprogs util-linux procps-ng iproute \
 && dnf clean all \
 && systemctl enable docker.service \
 && mkdir -p /etc/docker \
 && echo '{"firewall-backend": "nftables"}' > /etc/docker/daemon.json
# nftables: GitHub's runner kernels have no legacy iptables modules, which Fedora's iptables uses.
STOPSIGNAL SIGRTMIN+3
CMD ["/usr/sbin/init"]
