#!/usr/bin/env bash
# Bootstrap a fresh VPS into the single agent-platform k3s node.
#
# Assumes: Ubuntu Server 24.04 LTS (noble), amd64 or arm64, cgroup v2 (the
# default on 24.04), run as root on a machine with nothing else on it.
#
# What it does, in order:
#   1. installs packages (curl, systemd-zram-generator)
#   2. enables zram swap and the sysctls that go with it
#   3. writes /etc/rancher/k3s/config.yaml and the kubelet config file
#   4. installs a pinned k3s with its bundled Traefik, flannel and network
#      policy controller left on
#   5. waits for the node to be Ready and prints what to check
#
# Usage (from the directory holding this script and its config files):
#   sudo ./node-bootstrap.sh
#
# Safe to re-run: every step overwrites its own files and k3s's installer is
# idempotent. Override the k3s version with K3S_VERSION=... if needed.

set -euo pipefail

# Pinned k3s release. NEEDS CHECK against upstream before use: this tag was
# confirmed to exist on github.com/k3s-io/k3s/releases on 2026-12-05, but
# whether it is on the "stable" channel was not confirmed. Pick the newest
# patch of the minor listed at https://update.k3s.io/v1-release/channels
# under "stable".
K3S_VERSION="${K3S_VERSION:-v1.36.7+k3s1}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

log() { printf '\n==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

[[ "$(id -u)" -eq 0 ]] || die "run as root (sudo $0)"

for f in k3s-config.yaml kubelet-config.yaml zram-generator.conf 99-zram.conf; do
  [[ -f "$HERE/$f" ]] || die "missing $HERE/$f; copy the whole infra/bootstrap directory to the node"
done

# --- preflight -------------------------------------------------------------
log "Preflight"
# shellcheck disable=SC1091
. /etc/os-release
if [[ "${ID:-}" != "ubuntu" || "${VERSION_ID:-}" != "24.04" ]]; then
  echo "warning: written for Ubuntu 24.04, found ${PRETTY_NAME:-unknown}. Continuing."
fi
if [[ "$(stat -fc %T /sys/fs/cgroup)" != "cgroup2fs" ]]; then
  die "cgroup v2 is required (kubelet LimitedSwap needs it)"
fi
mem_kib="$(awk '/MemTotal/ {print $2}' /proc/meminfo)"
echo "memory: $((mem_kib / 1024)) MiB, cpus: $(nproc)"

# --- packages --------------------------------------------------------------
log "Installing packages"
export DEBIAN_FRONTEND=noninteractive
apt-get update -y
apt-get install -y --no-install-recommends curl ca-certificates systemd-zram-generator
# Cloud images ship the zram module in linux-modules-extra, which is not
# installed. Without it /dev/zram0 never appears and the swap unit times out.
if ! modinfo zram >/dev/null 2>&1; then
  apt-get install -y --no-install-recommends "linux-modules-extra-$(uname -r)"
fi
modprobe zram || die "the zram kernel module is not available for kernel $(uname -r)"

# --- zram swap -------------------------------------------------------------
log "Configuring zram swap"
install -m 0644 "$HERE/zram-generator.conf" /etc/systemd/zram-generator.conf
install -m 0644 "$HERE/99-zram.conf" /etc/sysctl.d/99-zram.conf
sysctl --system >/dev/null
systemctl daemon-reload
systemctl restart systemd-zram-setup@zram0.service
swapon --show

# Disk-backed swap (some provider images ship /swap.img) would sit behind
# zram at a lower priority. It is not removed automatically; say so.
if swapon --show=NAME --noheadings | grep -qv '^/dev/zram'; then
  echo "warning: non-zram swap is active (see above). Consider removing it from /etc/fstab."
fi

# --- k3s config ------------------------------------------------------------
log "Writing k3s and kubelet config"
install -d -m 0755 /etc/rancher/k3s
install -m 0600 "$HERE/k3s-config.yaml" /etc/rancher/k3s/config.yaml
install -m 0644 "$HERE/kubelet-config.yaml" /etc/rancher/k3s/kubelet-config.yaml

# --- k3s -------------------------------------------------------------------
log "Installing k3s ${K3S_VERSION}"
# The installer verifies the downloaded binary against the release checksums.
curl -sfL https://get.k3s.io \
  | INSTALL_K3S_VERSION="${K3S_VERSION}" INSTALL_K3S_EXEC="server" sh -s -

log "Waiting for the node to become Ready"
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
for _ in $(seq 1 60); do
  if k3s kubectl get nodes --no-headers 2>/dev/null | grep -q ' Ready '; then
    break
  fi
  sleep 5
done
k3s kubectl get nodes -o wide

node="$(k3s kubectl get nodes -o jsonpath='{.items[0].metadata.name}')"
log "Effective kubelet swap settings (expect failSwapOn=false, swapBehavior=LimitedSwap)"
k3s kubectl get --raw "/api/v1/nodes/${node}/proxy/configz" \
  | grep -o '"failSwapOn":[a-z]*\|"swapBehavior":"[A-Za-z]*"' || echo "warning: could not read configz"

log "Node allocatable"
k3s kubectl get node "$node" -o jsonpath='{.status.allocatable}'; echo

log "Done"
cat <<EOF
Next (see infra/README.md):
  - wait for kube-system pods: k3s kubectl -n kube-system get pods
  - fetch the kubeconfig over SSH (it is root-only, mode 0600):
      sudo cat /etc/rancher/k3s/k3s.yaml
EOF
