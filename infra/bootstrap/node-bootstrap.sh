#!/usr/bin/env bash
# Bootstrap a VPS into the single agent-platform k3s node.
#
# Assumes: Ubuntu Server 24.04 LTS (noble) or 22.04 LTS (jammy), amd64 or
# arm64, cgroup v2, run as root. Written for a machine with nothing else on
# it; it also handles a machine that already runs a single-server k3s with the
# SQLite datastore (see "Existing cluster" below). It does not touch the host
# firewall or any service other than k3s and the zram swap unit.
#
# What it does, in order:
#   1. installs packages (curl, systemd-zram-generator)
#   2. enables zram swap and the sysctls that go with it
#   3. writes /etc/rancher/k3s/config.yaml and the kubelet config file
#   4. installs a pinned k3s with its bundled Traefik, flannel and network
#      policy controller left on
#   5. waits for the node to be Ready and prints what to check
#
# Existing cluster (k3s is already installed): the script
#   - refuses a k3s downgrade and a server whose config file it did not write;
#   - stops k3s (the containers keep running) and copies the datastore, token,
#     credentials, unit file and binary to /root/agent-platform-backup-<time>;
#   - turns on secrets encryption the way the k3s docs require for a cluster
#     that has unencrypted Secrets ("Enable Secrets Encryption on an Existing
#     Cluster", docs.k3s.io/cli/secrets-encrypt): `secrets-encrypt enable`,
#     restart with the flag, `secrets-encrypt rotate-keys`, restart again.
#     That is two k3s restarts instead of one.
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
if [[ "${ID:-}" != "ubuntu" || ! "${VERSION_ID:-}" =~ ^(22|24)\.04$ ]]; then
  echo "warning: written for Ubuntu 24.04 and 22.04, found ${PRETTY_NAME:-unknown}. Continuing."
fi
if [[ "$(stat -fc %T /sys/fs/cgroup)" != "cgroup2fs" ]]; then
  die "cgroup v2 is required (kubelet LimitedSwap needs it)"
fi
mem_kib="$(awk '/MemTotal/ {print $2}' /proc/meminfo)"
echo "memory: $((mem_kib / 1024)) MiB, cpus: $(nproc)"

# An existing k3s server: decide here, before anything is changed.
existing=0
encryption="new"
if [[ -d /var/lib/rancher/k3s/server/db ]]; then
  existing=1
  command -v k3s >/dev/null || die "/var/lib/rancher/k3s/server/db exists but there is no k3s binary"
  systemctl is-active --quiet k3s || die "k3s is installed but not running; start it first"
  [[ -f /var/lib/rancher/k3s/server/db/state.db ]] \
    || die "the existing k3s does not use the SQLite datastore; this script handles only that"
  current="$(k3s --version | awk 'NR==1 {print $3}')"
  echo "existing k3s server: ${current}"
  if [[ "$(printf '%s\n%s\n' "$current" "$K3S_VERSION" | sort -V | tail -n 1)" != "$K3S_VERSION" ]]; then
    die "k3s ${current} is newer than the pinned ${K3S_VERSION}; refusing to downgrade (set K3S_VERSION)"
  fi
  if [[ -f /etc/rancher/k3s/config.yaml ]] && ! cmp -s "$HERE/k3s-config.yaml" /etc/rancher/k3s/config.yaml; then
    echo "note: /etc/rancher/k3s/config.yaml differs from k3s-config.yaml and will be replaced (a copy goes into the backup)."
  fi
  status="$(k3s secrets-encrypt status 2>&1 || true)"
  echo "$status"
  if echo "$status" | grep -q '^Encryption Status: Enabled'; then
    encryption="on"
  elif echo "$status" | grep -q 'no configuration file found'; then
    encryption="enable"
  elif echo "$status" | grep -q '^Current Rotation Stage: start'; then
    encryption="rotate"       # a previous run stopped after `enable` and the restart
  else
    die "unexpected secrets encryption state; finish or undo it by hand (docs.k3s.io/cli/secrets-encrypt)"
  fi
fi

# --- packages --------------------------------------------------------------
log "Installing packages"
export DEBIAN_FRONTEND=noninteractive
# needrestart (Ubuntu 22.04 and later) must only list services that use
# outdated libraries, never restart them from inside this script.
export NEEDRESTART_MODE=l
# Mirrors fail briefly while they sync; retry before giving up.
for attempt in 1 2 3 4 5; do
  apt-get update -y && break
  [[ "$attempt" -lt 5 ]] || die "apt-get update failed five times"
  sleep 30
done
apt-get install -y --no-install-recommends curl ca-certificates
# Cloud images ship the zram module in linux-modules-extra, which is not
# installed. Without it /dev/zram0 never appears and the swap unit times out.
# It goes in before systemd-zram-generator: on Ubuntu 22.04 that package's
# post-install script runs `modprobe zram` and fails without the module.
if ! modinfo zram >/dev/null 2>&1; then
  apt-get install -y --no-install-recommends "linux-modules-extra-$(uname -r)"
fi
apt-get install -y --no-install-recommends systemd-zram-generator
modprobe zram || die "the zram kernel module is not available for kernel $(uname -r)"

# --- zram swap -------------------------------------------------------------
log "Configuring zram swap"
# Releases before 1.0 (Ubuntu 22.04: 0.3.2) do not know "zram-size"; the
# legacy file sets the same size with zram-fraction and max-zram-size.
zram_conf="zram-generator.conf"
if dpkg --compare-versions "$(dpkg-query -W -f='${Version}' systemd-zram-generator)" lt 1.0; then
  zram_conf="zram-generator-legacy.conf"
fi
echo "using $zram_conf"
install -m 0644 "$HERE/$zram_conf" /etc/systemd/zram-generator.conf
install -m 0644 "$HERE/99-zram.conf" /etc/sysctl.d/99-zram.conf
sysctl --system >/dev/null
systemctl daemon-reload
systemctl restart systemd-zram-setup@zram0.service
# The generated swap unit is pulled in by swap.target at boot; start it now.
systemctl start dev-zram0.swap
swapon --show
swapon --show=NAME --noheadings | grep -q '^/dev/zram0' || die "zram swap is not active"

# Disk-backed swap (some provider images ship /swap.img) would sit behind
# zram at a lower priority. It is not removed automatically; say so.
if swapon --show=NAME --noheadings | grep -qv '^/dev/zram'; then
  echo "warning: non-zram swap is active (see above). Consider removing it from /etc/fstab."
fi

# --- existing cluster: secrets encryption, backup --------------------------
if [[ "$existing" -eq 1 ]]; then
  if [[ "$encryption" == "enable" ]]; then
    log "Preparing secrets encryption on the existing cluster"
    k3s secrets-encrypt enable
  fi
  backup="/root/agent-platform-backup-$(date -u +%Y-%m-%dT%H%M%SZ)"
  log "Stopping k3s (containers keep running) and backing up to $backup"
  # If anything below fails before the installer has started k3s again, start
  # it with whatever is installed, so the cluster is never left without a
  # control plane.
  trap 'systemctl is-active --quiet k3s || systemctl start k3s || true' EXIT
  systemctl stop k3s
  install -d -m 0700 "$backup"
  cp -a /var/lib/rancher/k3s/server "$backup/server"
  cp -a /usr/local/bin/k3s "$backup/k3s"
  cp -a /etc/systemd/system/k3s.service "$backup/"
  [[ -f /etc/systemd/system/k3s.service.env ]] && cp -a /etc/systemd/system/k3s.service.env "$backup/"
  [[ -d /etc/rancher/k3s ]] && cp -a /etc/rancher/k3s "$backup/etc-rancher-k3s"
  du -sh "$backup"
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
k3s kubectl get nodes --no-headers 2>/dev/null | grep -q ' Ready ' || die "the node did not become Ready"
k3s kubectl get nodes -o wide

# --- existing cluster: finish secrets encryption ---------------------------
if [[ "$existing" -eq 1 && "$encryption" != "on" ]]; then
  log "Encrypting the existing Secrets (rotate-keys, then one more k3s restart)"
  status="$(k3s secrets-encrypt status)"
  echo "$status"
  echo "$status" | grep -q '^Current Rotation Stage: start' \
    || die "expected rotation stage 'start' after the restart; not rotating. See docs.k3s.io/cli/secrets-encrypt"
  k3s secrets-encrypt rotate-keys
  for _ in $(seq 1 120); do
    k3s secrets-encrypt status 2>/dev/null | grep -q '^Current Rotation Stage: reencrypt_finished' && break
    sleep 5
  done
  k3s secrets-encrypt status | grep -q '^Current Rotation Stage: reencrypt_finished' \
    || die "re-encryption did not finish in 10 minutes; check 'journalctl -u k3s' before restarting k3s"
  systemctl restart k3s
  for _ in $(seq 1 60); do
    k3s kubectl get nodes --no-headers 2>/dev/null | grep -q ' Ready ' && break
    sleep 5
  done
fi
log "Secrets encryption (expect Enabled)"
# Right after a restart the server answers "runtime core not ready" for a
# few seconds.
for _ in $(seq 1 24); do
  k3s secrets-encrypt status >/dev/null 2>&1 && break
  sleep 5
done
k3s secrets-encrypt status
k3s secrets-encrypt status | grep -q '^Encryption Status: Enabled' || die "secrets encryption is not enabled"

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
