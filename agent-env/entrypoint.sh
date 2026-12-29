#!/bin/bash
# agent-env entrypoint: prepare /data, then run the T3 Code server headless.
# Runs as uid 1000 under tini, with a read-only root filesystem; only /data
# and /tmp are writable. See agent-env/README.md.
set -euo pipefail

: "${T3_PORT:=3773}"
: "${T3CODE_HOME:=/data/t3}"
export HOME="${HOME:-/data/home}" T3CODE_HOME

# The label T3 shows for this environment on the owner's devices. Without
# it T3 uses the pod's hostname.
if [[ -n "${T3_ENV_LABEL:-}" ]]; then
  export T3CODE_ENVIRONMENT_LABEL="$T3_ENV_LABEL"
fi

if [[ ! -w /data ]]; then
  echo "agent-env: /data is not writable by uid $(id -u); mount a volume there" >&2
  exit 1
fi

mkdir -p "$HOME" "$T3CODE_HOME/userdata" /data/repos

# First start only: seed T3 server settings (worktree cleanup). Later changes
# made in T3's Settings are kept.
if [[ ! -e "$T3CODE_HOME/userdata/settings.json" ]]; then
  cp /opt/agent-env/settings.json "$T3CODE_HOME/userdata/settings.json"
  echo "agent-env: seeded $T3CODE_HOME/userdata/settings.json"
fi

# Nix lives on the volume mounted at /nix, because the root filesystem is
# read-only and agents add packages to the store. Copy in the release from the
# image when it is not there yet: on a new volume and after a Nix update. The
# GC root keeps `nix store gc` from deleting Nix itself.
seed_nix() {
  local seed=/opt/nix-seed nix path
  nix=/nix/store/$(cat "$seed/nix-path") || return 1
  [[ "$(readlink /nix/var/nix/gcroots/agent-env-nix)" != "$nix" ]] || return 0
  mkdir -p /nix/store /nix/var/nix/gcroots || return 1
  for path in "$seed"/store/*; do
    path=${path##*/}
    [[ ! -e "/nix/store/$path" ]] || continue
    # An interrupted copy leaves only the .seed name behind.
    if [[ -e "/nix/store/$path.seed" ]]; then
      chmod -R u+w "/nix/store/$path.seed" && rm -rf "/nix/store/$path.seed" || return 1
    fi
    cp -R --preserve=mode,links,timestamps "$seed/store/$path" "/nix/store/$path.seed" || return 1
    mv -T "/nix/store/$path.seed" "/nix/store/$path" || return 1
  done
  "$nix/bin/nix-store" --load-db < "$seed/.reginfo" || return 1
  ln -sfn "$nix" /nix/var/nix/gcroots/agent-env-nix || return 1
  echo "agent-env: installed ${nix##*/} in /nix"
}
if [[ -w /nix ]]; then
  seed_nix || echo "agent-env: could not set up Nix; continuing without it" >&2
else
  echo "agent-env: /nix is not a writable volume; Nix is not available" >&2
fi

# Every start: install the image's skills where Claude Code and Codex load user
# skills, replacing older copies so they always match the tools in this image.
# The github skill only where git and gh get App tokens (AGENT_GITHUB_APP=1).
for skills in "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/skills" "$HOME/.agents/skills"; do
  mkdir -p "$skills"
  rm -rf "$skills/ap" "$skills/nix" "$skills/github"
  cp -R /opt/agent-env/skills/ap "$skills/ap"
  cp -R /opt/agent-env/skills/nix "$skills/nix"
  if [[ "${AGENT_GITHUB_APP:-}" == 1 ]]; then
    cp -R /opt/agent-env/skills/github "$skills/github"
  fi
done

# Git identity for agent commits, only if none is configured yet.
if ! git config --global user.name >/dev/null; then
  git config --global user.name "${T3_ENV_LABEL:-agent-env} agent"
  git config --global user.email "agent@${T3_ENV_LABEL:-agent-env}.invalid"
fi
# With AGENT_GITHUB_APP=1 (cluster-main), git gets GitHub HTTPS credentials
# from the gateway: one repository, one hour (docs/github-app.md). The empty
# first helper clears any other, so none can answer first or save the token.
if [[ "${AGENT_GITHUB_APP:-}" == 1 ]]; then
  git config --global --replace-all credential.https://github.com.helper ''
  git config --global --add credential.https://github.com.helper '!/usr/local/bin/ap github credential'
  git config --global credential.https://github.com.useHttpPath true
  export GIT_TERMINAL_PROMPT=0
fi

if [[ -z "${ANTHROPIC_API_KEY:-}${CLAUDE_CODE_OAUTH_TOKEN:-}" ]]; then
  echo "agent-env: neither ANTHROPIC_API_KEY nor CLAUDE_CODE_OAUTH_TOKEN is set; Claude threads will fail until one is" >&2
fi

# `t3 serve` prints a one-time admin pairing token, its URL and a QR code at
# startup. Keep those out of the logs; pair with `t3 pair` instead.
redact() {
  # mawk (Debian's awk) block-buffers piped input unless interactive.
  mawk -W interactive '
    /^(Token|Pairing URL|App link): / {
      if (!said) print "agent-env: startup pairing details hidden; run `t3 pair` in the container to pair a device"
      said = 1; fflush(); next
    }
    /█|▀|▄/ { next }   # QR code rows
    { print; fflush() }
  '
}

# With AGENT_CHAT=1 (cluster-untrusted), answer people who write to the Telegram
# bot (docs/agent-env.md, "Chat"). It waits for T3, and starts again if it ends.
# It logs message numbers and errors, never what people write.
if [[ "${AGENT_CHAT:-}" == 1 ]]; then
  (
    until curl -fsS -o /dev/null -m 2 "http://127.0.0.1:$T3_PORT/.well-known/t3/environment" 2>/dev/null; do sleep 2; done
    while true; do
      /usr/local/bin/ap chat-bridge --workers "${AGENT_CHAT_WORKERS:-2}" || true
      sleep 10
    done
  ) &
fi

cd /data/repos
exec /opt/t3/t3 serve \
  --host "${T3_HOST:-0.0.0.0}" \
  --port "$T3_PORT" \
  --base-dir "$T3CODE_HOME" \
  --no-browser \
  "$@" > >(redact) 2>&1
