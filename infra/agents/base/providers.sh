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

install_package @openai/codex/-/codex-0.180.0-linux-x64.tgz \
  27834356eb39a264c22bea2737e6bc28551c5e63f675d737141fc53e292b1907c8539789c8c67fe60bb96efa78f7ef696dbbf1d98c0ee950ccaa64fe6ab73242 \
  codex 3 package/vendor/x86_64-unknown-linux-musl/{bin,codex-path/rg,codex-resources/bwrap} || not_installed codex
# OpenCode 2 is a different npm package from OpenCode 1 (opencode-ai).
install_package @opencode/cli-linux-x64-baseline/-/cli-linux-x64-baseline-2.7.0.tgz \
  562fba10e15ff0b79b9191cec1fd46c96e0510316af4727ff819fd82763d99ee84a954fb5f550a1c45bbe8ede1efe52281f4e9c657fcdebd07c1d1cf70468a43 \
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
  # Threads that nobody picks a model for need a default.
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

# One rules file for all three tools, where the environment mounts one
# (cluster-main). A file or link that is already there stays, so replacing any
# of these links with a file on the volume overrides the rules for good.
link_rules() {
  local path=$1 target=$2
  if [[ -e $path || -L $path ]]; then return; fi
  mkdir -p "${path%/*}" && ln -s "$target" "$path" ||
    echo "providers: could not link $path to the rules" >&2
}
if [[ -r /etc/agent-rules/AGENTS.md ]]; then
  link_rules "$HOME/.agents/AGENTS.md" /etc/agent-rules/AGENTS.md
  for path in .claude/CLAUDE.md .claude-api/CLAUDE.md .codex/AGENTS.md .config/opencode/AGENTS.md; do
    link_rules "$HOME/$path" "$HOME/.agents/AGENTS.md"
  done
fi

exec /opt/agent-env/entrypoint.sh "$@"
