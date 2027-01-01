"""Tests for agents/cluster-main/claude/self-pkill.py. Run by validate.sh."""
import pathlib
import runpy
import unittest

HOOK = pathlib.Path(__file__).parents[1] / "agents/cluster-main/claude/self-pkill.py"
problem = runpy.run_path(str(HOOK))["problem"]

KILLS_ITSELF = [
    'pkill -f "http.server 8765"; sleep 1',
    "ls; pkill -f remote-debugging-port=9333; true",
    "pkill -9 -f 'go vet ./internal/server/'",
    "kill $(pgrep -f 'vite dev')",
    'echo "$(pkill -f vite)"',
    "while pgrep -f scripts/build.sh; do sleep 1; done",
    "bash -c 'pkill -f vite'",
    "bash <<'EOF'\npkill -f vite\nEOF",
    "cat > a.txt <<'EOF'\nhello\nEOF\npkill -f vite",
    "echo \"it's\" # don't\npkill -f vite",
]
FINE = [
    "pkill -f '[h]ttp.server 8765'",
    "pkill vite",
    "pgrep -af vite",
    "cat > notes.md <<'EOF'\nnever run pkill -f vite\nEOF",
    "python3 - <<'EOF'\nprint('pkill -f vite')\nEOF",
    "git commit -m 'explain why pkill -f vite fails'",
    'rg "pkill -f vite" docs',
    "ls # pkill -f vite",
]


class SelfPkill(unittest.TestCase):
    def test_denied(self):
        for command in KILLS_ITSELF:
            with self.subTest(command):
                self.assertIsNotNone(problem(command))

    def test_allowed(self):
        for command in FINE:
            with self.subTest(command):
                self.assertIsNone(problem(command))


if __name__ == "__main__":
    unittest.main()
