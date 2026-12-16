#!/bin/bash
# T3 launches this executable only for the separate, metered instance.
set -eu
[[ ${T3_ENV_LABEL:-} == cluster-main ]]
unset CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_AUTH_TOKEN
export ANTHROPIC_API_KEY="${CLAUDE_API_FALLBACK_KEY:?Missing Claude fallback key}"
exec /usr/local/bin/claude "$@"
