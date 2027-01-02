"""PreToolUse hook for Claude Code's Bash tool, registered in managed-settings.json.

`pkill -f X` and `pgrep -f X` also match the shell that runs them, because X is
in that shell's own command line. With pkill, or kill $(pgrep ...), the shell
dies (exit 144) and the rest of the command is lost. In a wait loop pgrep always
finds itself, so the loop never ends. Deny both and say what to run instead.

Text that only mentions pkill does not count: quoted strings, heredoc bodies and
comments, unless a shell runs them (`bash -c '...'`, `bash <<EOF`).

Tests: infra/scripts/test_self_pkill.py
"""
import json
import re
import sys

CALL = re.compile(
    r"\bp(?:kill|grep)\s+((?:-{1,2}[\w=-]+\s+(?:\d+\s+)?)*)(?:--\s+)?"
    r"(\"[^\"]*\"|'[^']*'|[^\s;|&)]+)"
)
HEREDOC = re.compile(r"<<-?[ \t]*(['\"]?)(\w+)\1")
RUNS_HEREDOC = re.compile(r"(?:^|[;&|(\n])\s*(?:ba|z|da)?sh\b[^;&|\n]*$")
RUNS_STRING = re.compile(r"(?:\b(?:ba|z|da)?sh\s+(?:-\w+\s+)*-\w*c|\beval)\s+$")


def executed(c):
    """For each character of command c: is it code the shell runs?"""
    code = [True] * len(c)
    bodies = []  # heredocs opened on the current line: (terminator, is code)
    i = 0
    while i < len(c):
        ch = c[i]
        if ch == "\\":
            i += 2
        elif ch in "'\"":
            end = i + 1
            while end < len(c) and c[end] != ch:
                end += 2 if ch == '"' and c[end] == "\\" else 1
            if not RUNS_STRING.search(c[:i]):
                code[i:end] = [False] * len(code[i:end])
                if ch == '"':  # "$(...)" still runs
                    for m in re.finditer(r"\$\([^)]*\)|`[^`]*`", c[i:end]):
                        code[i + m.start():i + m.end()] = [True] * len(m[0])
            i = end + 1
        elif ch == "#" and (i == 0 or c[i - 1] in " \t\n;"):
            end = c.find("\n", i)
            end = len(c) if end < 0 else end
            code[i:end] = [False] * (end - i)
            i = end
        elif c.startswith("<<<", i):
            i += 3
        elif ch == "<" and (m := HEREDOC.match(c, i)):
            bodies.append((m[2], bool(RUNS_HEREDOC.search(c[:i]))))
            i = m.end()
        elif ch == "\n" and bodies:
            i += 1
            for word, runs in bodies:
                m = re.compile(rf"^\t*{word}$", re.M).search(c, i)
                end = m.end() if m else len(c)
                if not runs:
                    code[i:end] = [False] * (end - i)
                i = end
            bodies = []
        else:
            i += 1
    return code


def problem(c):
    """Why command c would hit its own shell, or None."""
    code = executed(c)
    for m in CALL.finditer(c):
        if not code[m.start()]:
            continue
        flags, pat = m[1], m[2].strip("\"'")
        kills = m[0].startswith("pkill") or re.search(r"\bkill\b", c)
        loops = re.search(r"\b(while|until|for)\b", c)
        if not (kills or loops) or not re.search(r"(^|\s)-\w*f|--full", flags):
            continue
        try:
            hit = re.search(pat, c)
        except re.error:
            continue
        if hit:
            safe = re.sub(r"[A-Za-z0-9]", lambda x: f"[{x[0]}]", pat, count=1)
            end = "kill itself (exit 144)" if kills else "wait for itself forever"
            return (
                f"'{pat}' also matches this shell's own command line, so the command would {end}. "
                f"Use '{safe}', which matches the same processes but not this shell, or kill by PID or port."
            )
    return None


if __name__ == "__main__":
    reason = problem(json.load(sys.stdin).get("tool_input", {}).get("command", ""))
    if reason:
        print(json.dumps({"hookSpecificOutput": {
            "hookEventName": "PreToolUse",
            "permissionDecision": "deny",
            "permissionDecisionReason": reason,
        }}))
