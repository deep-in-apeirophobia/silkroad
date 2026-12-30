package ap

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeT3 stands in for the t3 CLI: it logs each call with its stdin and answers
// as T3 0.1.15 does (checked against the real one).
const fakeT3 = `#!/bin/sh
in=$(cat)
printf '%s|%s\n' "$*" "$in" >> "$FAKE_T3/calls"
case "$1 $2" in
"project add") touch "$FAKE_T3/project" ;;
"thread list") echo '[{"threadId":"mcp:else","title":"other"},{"threadId":"mcp:found","title":"Telegram #5: --help"}]' ;;
"thread start" | "thread send")
	if [ "$2" = send ] && [ -e "$FAKE_T3/gone" ]; then echo "Thread mcp:old was not found." >&2; exit 1; fi
	if [ -e "$FAKE_T3/norun" ]; then echo "Run r1 was not found." >&2; exit 1; fi
	if [ "$2" = start ] && [ ! -e "$FAKE_T3/project" ]; then echo "No T3 Code project matches 'x'." >&2; exit 1; fi
	[ ! -e "$FAKE_T3/slow" ] || exec sleep 5
	cat "$FAKE_T3/out"; exit "$(cat "$FAKE_T3/rc" 2>/dev/null || echo 0)" ;;
esac
`

const (
	t3Done   = `{"threadId":"mcp:new","runId":"run:1","status":"completed","reply":"the answer","error":null}`
	t3Failed = `{"threadId":"mcp:new","runId":"run:1","status":"failed","reply":null,"error":"/secret/path"}`
	chatKey  = "00000000000000000000000000000000000000000000000000000000000000aa"
)

func TestChatBridge(t *testing.T) {
	for name, tc := range map[string]struct {
		thread      string
		files       map[string]string
		existing    bool // the project folder is there
		wantAnswer  string
		wantThread  string
		wantCalls   []string
		refuseFirst bool
	}{
		"new person": {
			files: map[string]string{"out": t3Done}, wantAnswer: "the answer", wantThread: "mcp:new",
			wantCalls: []string{"project add --title=telegram-42 -- DIR/telegram-42|", "thread start --wait --json --title=Telegram #5: --help -- DIR/telegram-42 -|INTRO --help"},
		},
		"folder without project": {
			files: map[string]string{"out": t3Done}, existing: true, wantAnswer: "the answer", wantThread: "mcp:new",
			wantCalls: []string{"thread start", "project add", "thread start"},
		},
		"known thread": {
			thread: "mcp:old", files: map[string]string{"out": t3Done}, wantAnswer: "the answer", wantThread: "mcp:old",
			wantCalls: []string{"thread send --wait --json -- mcp:old -|--help"},
		},
		"thread gone": {
			thread: "mcp:old", files: map[string]string{"gone": "", "out": t3Done}, wantAnswer: "the answer", wantThread: "mcp:new",
			wantCalls: []string{"thread send", "thread start"},
		},
		"failed run": {
			thread: "mcp:old", files: map[string]string{"out": t3Failed, "rc": "1"}, wantAnswer: "The agent could not answer", wantThread: "mcp:old",
		},
		"failed first run": {
			files: map[string]string{"out": t3Failed, "rc": "1"}, wantAnswer: "The agent could not answer", wantThread: "mcp:new",
		},
		"question in T3": {
			thread: "mcp:old", files: map[string]string{"out": strings.Replace(t3Done, "completed", "waiting", 1), "rc": "2"},
			wantAnswer: "only be given inside T3", wantThread: "mcp:old",
		},
		"too long": {
			files: map[string]string{"slow": ""}, wantAnswer: "taking longer", wantThread: "mcp:found",
		},
		"nonsense": {
			thread: "mcp:old", files: map[string]string{"out": "hello"}, wantAnswer: "The agent could not answer", wantThread: "mcp:old",
		},
		"usage limit": {
			thread: "mcp:old", files: map[string]string{"out": strings.Replace(t3Failed, "/secret/path", "You've hit your 5-hour limit · resets 1am", 1), "rc": "1"},
			wantAnswer: "reached its usage limit", wantThread: "mcp:old",
		},
		"another not found": {
			thread: "mcp:old", files: map[string]string{"norun": ""}, wantAnswer: "The agent could not answer", wantThread: "mcp:old",
		},
		"delivery fails for a while": {
			thread: "mcp:old", files: map[string]string{"out": t3Done}, refuseFirst: true, wantAnswer: "the answer", wantThread: "mcp:old",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, "t3"), []byte(fakeT3), 0o755)
			for f, body := range tc.files {
				os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644)
			}
			if tc.existing {
				os.Mkdir(filepath.Join(dir, "telegram-42"), 0o755)
			}
			t.Setenv("FAKE_T3", dir)
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			answer, thread, refuse := "", "", 0
			if tc.refuseFirst {
				refuse = 8
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]string
				b, _ := io.ReadAll(r.Body)
				json.Unmarshal(b, &body)
				switch r.URL.Path {
				case "/v1/chat/next":
					json.NewEncoder(w).Encode(chatJob{ID: 7, TelegramID: 42, Chat: 5, Title: "--help", Thread: tc.thread, Intro: "INTRO ", Text: "--help", Key: chatKey})
				case "/v1/chat/7/done":
					if refuse > 0 { // an expired token, then a deploy
						http.Error(w, "{}", map[bool]int{true: 401, false: 503}[refuse > 6])
						refuse--
						return
					}
					answer, thread = body["text"], body["thread"]
				default:
					t.Error(r.URL.Path)
				}
			}))
			defer srv.Close()
			b := chatBridge{client: func() (*Client, error) { return NewClient(&Config{GatewayURL: srv.URL, Token: "t"}, nil), nil }, ready: func() error { return nil }, dir: dir, home: dir, instance: "i",
				logf: t.Logf, limit: 2 * time.Second, pause: time.Millisecond}
			if err := b.step(); err != nil {
				t.Fatal(err)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if !strings.Contains(answer, tc.wantAnswer) || strings.Contains(answer, "/secret") || thread != tc.wantThread {
				t.Fatalf("answer %q thread %q\n%s", answer, thread, calls)
			}
			rest := strings.ReplaceAll(string(calls), dir, "DIR")
			for _, want := range tc.wantCalls {
				i := strings.Index(rest, want)
				if i < 0 {
					t.Fatalf("no %q in order in\n%s", want, calls)
				}
				rest = rest[i+len(want):]
			}
		})
	}
}

// In a person's project, `ap share --user` carries their key; elsewhere not.
func TestChatKey(t *testing.T) {
	home := t.TempDir()
	b := chatBridge{home: home}
	if err := b.saveKey(chatJob{TelegramID: 42, Key: chatKey}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"repos/telegram-42/app", "repos/telegram-43", "repos/other"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		dir string
		key bool
	}{{"repos/telegram-42/app", true}, {"repos/telegram-43", false}, {"repos/other", false}} {
		t.Chdir(filepath.Join(home, tc.dir))
		if got := chatKeyHere(os.Getenv) == chatKey; got != tc.key {
			t.Fatal(tc.dir, got)
		}
	}
}
