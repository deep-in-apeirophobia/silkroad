#!/bin/bash
# Runs under tini before the image entrypoint. Cache on the pod's own volume,
# so restarts work offline and the untrusted recycler discards everything.
set -euo pipefail
umask 077
cache=/data/provider-cache
tools=$cache/installed
mkdir -p "$tools" "$HOME" "$T3CODE_HOME/userdata"

# Use the native Linux packages. Check npm dist.integrity before extracting
# any executable, including on a retry after an interrupted first boot.
# Every step returns on failure itself: `set -e` is off inside a function
# called with ||.
install_package() {
  local path=$1 digest=$2 binary=$3 strip=$4
  local archive=$cache/${path##*/}
  shift 4
  if [[ -x "$tools/bin/$binary" && -f "$archive.installed" ]]; then
    return
  fi
  if ! echo "$digest  $archive" | sha512sum --check --status 2>/dev/null; then
    curl -fsSL --retry 4 --retry-all-errors --retry-max-time 60 --connect-timeout 10 --max-time 180 \
      -o "$archive.part" "https://registry.npmjs.org/$path" || return 1
    echo "$digest  $archive.part" | sha512sum --check --status || return 1
    mv "$archive.part" "$archive" || return 1
  fi
  tar -xzf "$archive" -C "$tools" --strip-components="$strip" "$@" || return 1
  touch "$archive.installed" || return 1
  rm -f "$archive"
}
# T3 must start without npm: Claude is in the image. The next start retries.
not_installed() {
  echo "providers: could not install $1; continuing without it until the next restart" >&2
}

install_package @openai/codex/-/codex-0.178.0-linux-x64.tgz \
  07ffab9d71aa0bae5324edbd3c4dfc4765bfabe7dd51ede5ffe10cb52b4c2f9976fb444758efbef14da7398333dba09821e5cee1bfe6e9e425b866e2f54a5bfa \
  codex 3 package/vendor/x86_64-unknown-linux-musl/{bin,codex-path/rg,codex-resources/bwrap} || not_installed codex
install_package opencode-linux-x64-baseline/-/opencode-linux-x64-baseline-1.19.6.tgz \
  e75e22d5c8fc64672040a5e0dc4a807b6615579203ec42b7bba2ee22ab123e1a559d60f05a38897a363384e5876d1318a5f6d56ede831da6ecf4151bc079fbce \
  opencode 1 package/bin/opencode || not_installed opencode

export PATH="$tools/bin:$tools/codex-path:$PATH"
# OpenCode reads OPENROUTER_API_KEY directly. Keep the other providers'
# credentials from making them appear in OpenCode's model list.
export OPENCODE_CONFIG_CONTENT='{"enabled_providers":["openrouter"],"autoupdate":false}'
# Keep a ChatGPT sign-in made in the pod: the key would replace it and move
# usage to API billing.
if [[ -n "${OPENAI_API_KEY:-}" ]] && command -v codex >/dev/null &&
  ! jq -e '.tokens' "${CODEX_HOME:-$HOME/.codex}/auth.json" >/dev/null 2>&1; then
  printf '%s' "$OPENAI_API_KEY" | codex login --with-api-key || echo "providers: codex login failed" >&2
fi

# Claude Code favors ANTHROPIC_API_KEY over a subscription in SDK mode.
# Only the separate main-only API launcher maps the fallback key to it.
subscription=false
fallback=false
if [[ -n ${CLAUDE_CODE_OAUTH_TOKEN:-} ]]; then
  subscription=true
  unset ANTHROPIC_API_KEY
  if [[ ${T3_ENV_LABEL:-} == cluster-main && -n ${CLAUDE_API_FALLBACK_KEY:-} ]]; then
    fallback=true
    # The fallback has its own Claude home (homePath below). The entrypoint
    # installs the image's skills in the default one only.
    mkdir -p "$HOME/.claude-api/skills"
    for skill in /opt/agent-env/skills/*; do
      ln -sfn "$HOME/.claude/skills/${skill##*/}" "$HOME/.claude-api/skills/${skill##*/}"
    done
  fi
fi

# Empty means unset: a Secret can blank a value that another one had set.
if [[ -z ${CLAUDE_CODE_OAUTH_TOKEN:-} ]]; then unset CLAUDE_CODE_OAUTH_TOKEN; fi
if [[ -z ${ANTHROPIC_API_KEY:-} ]]; then unset ANTHROPIC_API_KEY; fi
claude=false
if [[ -n ${CLAUDE_CODE_OAUTH_TOKEN:-}${ANTHROPIC_API_KEY:-} ]]; then claude=true; fi

# Add missing instances and seed defaults. Keep unrelated user settings.
settings=$T3CODE_HOME/userdata/settings.json
source_file=$settings
if [[ ! -e $settings ]]; then source_file=/opt/agent-env/settings.json; fi
jq --argjson claude "$claude" --argjson subscription "$subscription" --argjson fallback "$fallback" '
  (reduce ["claudeAgent", "codex", "opencode"][] as $driver (.;
    .providerInstances[$driver] //= {driver: $driver, enabled: true, config: {}}))
  # Threads that nobody picks a model for need a default, such as those the
  # Telegram chat starts.
  | if $claude then .defaultModelSelection //= {instanceId:"claudeAgent", model:"claude-sonnet-5-5"} else . end
  | if $subscription then .providerInstances.claudeAgent.displayName //= "Claude Max"
    elif .providerInstances.claudeAgent.displayName == "Claude Max" then del(.providerInstances.claudeAgent.displayName)
    else . end
  | if $fallback then
      .providerInstances.claudeAgent.usageAccess //= "allowed"
      | .providerInstances.claudeApi = {
          driver:"claudeAgent", enabled:true, displayName:"Claude API", usageAccess:"denied",
          config:{binaryPath:"/etc/t3-providers/claude-api.sh", homePath:"/data/home/.claude-api"}
        }
      | .fallbackModelSelection //= {instanceId:"claudeApi", model:"claude-sonnet-5-5"}
    elif .providerInstances.claudeApi.config.binaryPath == "/etc/t3-providers/claude-api.sh" then
      del(.providerInstances.claudeApi)
      | if .fallbackModelSelection.instanceId == "claudeApi" then del(.fallbackModelSelection) else . end
    else . end
' "$source_file" > "$settings.tmp"
mv "$settings.tmp" "$settings"

exec /opt/agent-env/entrypoint.sh "$@"
