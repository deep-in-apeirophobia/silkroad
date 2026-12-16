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

# Every start: install the `ap` skill where Claude Code and Codex load user
# skills, replacing any older copy so it always matches the `ap` in this image.
for skills in "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/skills" "$HOME/.agents/skills"; do
  mkdir -p "$skills"
  rm -rf "$skills/ap"
  cp -R /opt/agent-env/skills/ap "$skills/ap"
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

cd /data/repos
exec /opt/t3/t3 serve \
  --host "${T3_HOST:-0.0.0.0}" \
  --port "$T3_PORT" \
  --base-dir "$T3CODE_HOME" \
  --no-browser \
  "$@" > >(redact) 2>&1
