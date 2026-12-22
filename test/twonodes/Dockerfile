# One machine of scripts/two-nodes.sh: Debian with systemd as PID 1 in a container, and what Kild asks a
# server and a node to have. Made the way kind makes its node image (systemd, containerd inside, cgroup v2):
# https://kind.sigs.k8s.io/docs/design/principles/
# https://github.com/kubernetes-sigs/kind/blob/main/images/base/Dockerfile
FROM debian:13.8-slim

# systemd reads it, and then leaves what belongs to the host alone: https://systemd.io/CONTAINER_INTERFACE/
ENV container=docker
STOPSIGNAL SIGRTMIN+3

RUN apt-get update && apt-get install -y --no-install-recommends \
	systemd sudo procps kmod mount iproute2 nftables wireguard-tools uidmap git crun ca-certificates curl gnupg jq

# The commands Kild shows its users (plugins/hostreq), word for word: scripts/units_test.go compares them.
RUN sudo apt-get update && sudo apt-get install -y containerd
RUN sudo apt-get update && sudo apt-get install -y apt-transport-https ca-certificates curl gnupg && curl -fsSL https://gvisor.dev/archive.key | sudo gpg --dearmor --yes -o /usr/share/keyrings/gvisor-archive-keyring.gpg && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main" | sudo tee /etc/apt/sources.list.d/gvisor.list >/dev/null && sudo apt-get update && sudo apt-get install -y runsc

# As kind does: no units that manage hardware, the kernel or a login, and no kernel log in the journal.
# An empty machine-id gets a new one on every start: Kild tells machines apart by it.
RUN find /usr/lib/systemd/system/sysinit.target.wants -name systemd-tmpfiles-setup.service -delete && \
	rm -f /usr/lib/systemd/system/multi-user.target.wants/* /etc/systemd/system/*.wants/* \
		/usr/lib/systemd/system/local-fs.target.wants/* /usr/lib/systemd/system/basic.target.wants/* \
		/usr/lib/systemd/system/sockets.target.wants/*udev* /usr/lib/systemd/system/sockets.target.wants/*initctl* && \
	systemctl mask systemd-binfmt.service && \
	systemctl enable containerd.service && \
	mkdir -p /etc/systemd/journald.conf.d && \
	printf '[Journal]\nReadKMsg=no\n' >/etc/systemd/journald.conf.d/container.conf && \
	: >/etc/machine-id

# systemd shares / with the mount namespaces below it, except in a container (kind's entrypoint does the same).
CMD ["/bin/sh", "-c", "mount --make-rshared / && exec /usr/lib/systemd/systemd"]
