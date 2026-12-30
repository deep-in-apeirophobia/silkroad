package inboxe2e

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The test binary doubles as `claude`: run.sh mounts it at that name. As an
// agent it speaks the stream-json protocol that T3 0.1.15 uses with Claude
// Code; with -p it is the inbox's topic classifier. It has no model: it reports
// every #tag it was ever shown in its session, which is how the test sees what
// one person's agent knows, and obeys the !words in the newest message.

// stateDir is shared by the test and the stand-in. T3 passes the stand-in no
// environment of the test's choosing, so the path is fixed.
const stateDir = "/tmp/inbox-e2e"

var tagRE = regexp.MustCompile(`#[a-z0-9-]+`)

// standinCall is one record of what the stand-in was given.
type standinCall struct {
	Kind   string // "agent" or "router"
	Args   []string
	Dir    string
	Prompt string
}

func record(c standinCall) {
	f, err := os.OpenFile(filepath.Join(stateDir, "calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	b, _ := json.Marshal(c)
	f.Write(append(b, '\n'))
}

func standin() int {
	args := os.Args[1:]
	if slices.Contains(args, "--version") {
		fmt.Println("2.1.337 (Claude Code)")
		return 0
	}
	if slices.Contains(args, "-p") {
		return standinRouter(args)
	}
	return standinAgent(args)
}

// standinRouter sorts by a word like about:garden: the conversation whose
// title or last message has the same one, else a new title.
func standinRouter(args []string) int {
	in, _ := io.ReadAll(os.Stdin)
	record(standinCall{Kind: "router", Args: args, Prompt: string(in)})
	var q struct {
		Message       string
		Conversations []struct {
			ID          string
			Title       string
			LastMessage string `json:"last_message"`
		}
	}
	if err := json.Unmarshal(in, &q); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	word := regexp.MustCompile(`about:[a-z]+`).FindString(q.Message)
	answer := map[string]string{"title": word}
	switch {
	case strings.Contains(q.Message, "!badroute"):
		b, _ := os.ReadFile(filepath.Join(stateDir, "foreign-conversation"))
		answer = map[string]string{"conversation_id": string(b)}
	case word == "":
		fmt.Println("I am not sure.")
		return 0
	default:
		for _, c := range q.Conversations {
			if strings.Contains(c.Title+" "+c.LastMessage, word) {
				answer = map[string]string{"conversation_id": c.ID}
				break
			}
		}
	}
	json.NewEncoder(os.Stdout).Encode(answer)
	return 0
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:]
}

func standinAgent(args []string) int {
	session := ""
	for i, a := range args {
		for _, name := range []string{"--session-id", "--resume"} {
			if v, ok := strings.CutPrefix(a, name+"="); ok {
				session = v
			} else if a == name && i+1 < len(args) {
				session = args[i+1]
			}
		}
	}
	if session == "" {
		session = newUUID()
	}
	dir, _ := os.Getwd()
	emit := func(v map[string]any) {
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}
	const model = "claude-sonnet-5-5"
	usage := map[string]int{"input_tokens": 1, "output_tokens": 1, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}

	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return 0
		}
		var m struct {
			Type      string
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string
				Servers map[string]any
			}
			Message struct{ Content json.RawMessage }
		}
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch m.Type {
		case "control_request":
			resp := map[string]any{}
			switch m.Request.Subtype {
			case "initialize":
				resp = map[string]any{"commands": []any{}, "agents": []any{}, "output_style": "default",
					"available_output_styles": []string{"default"},
					"models":                  []any{map[string]string{"value": model, "displayName": "Stand-in", "description": ""}},
					"account":                 map[string]string{"apiKeySource": "ANTHROPIC_API_KEY"}, "pid": os.Getpid()}
			case "mcp_set_servers":
				added := []string{}
				for name := range m.Request.Servers {
					added = append(added, name)
				}
				resp = map[string]any{"added": added, "removed": []string{}, "errors": map[string]string{}}
			}
			emit(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": m.RequestID, "response": resp}})
		case "user":
			prompt := contentText(m.Message.Content)
			record(standinCall{Kind: "agent", Args: args, Dir: dir, Prompt: prompt})
			emit(map[string]any{"type": "system", "subtype": "init", "cwd": dir, "session_id": session, "tools": []string{},
				"mcp_servers": []any{}, "model": model, "permissionMode": "bypassPermissions", "slash_commands": []string{},
				"apiKeySource": "ANTHROPIC_API_KEY", "claude_code_version": "2.1.337", "output_style": "default",
				"agents": []string{}, "skills": []string{}, "plugins": []string{}, "uuid": newUUID()})
			reply := standinTurn(dir, session, prompt)
			emit(map[string]any{"type": "assistant", "parent_tool_use_id": nil, "session_id": session, "uuid": newUUID(),
				"message": map[string]any{"id": "msg_" + newUUID(), "type": "message", "role": "assistant", "model": model,
					"content":     []any{map[string]string{"type": "text", "text": reply}},
					"stop_reason": "end_turn", "stop_sequence": nil, "usage": usage}})
			emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "duration_ms": 1, "duration_api_ms": 1,
				"num_turns": 1, "result": reply, "stop_reason": "end_turn", "session_id": session, "total_cost_usd": 0,
				"usage": usage, "modelUsage": map[string]any{}, "permission_denials": []any{}, "uuid": newUUID()})
		}
	}
}

func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct{ Text string }
	json.Unmarshal(raw, &blocks)
	for _, b := range blocks {
		s += b.Text
	}
	return s
}

var (
	conversationRE = regexp.MustCompile(`\[inbox job_[0-9a-f]+\] conversation (c[a-z2-7]{10})\n`)
	messagesRE     = regexp.MustCompile(`(?s)\n--- messages ([0-9a-f]{16})\n(.*)$`)
)

// standinTurn does what the newest message asks and answers with what the
// session has seen.
func standinTurn(dir, session, prompt string) string {
	conv, text := "", ""
	if m := conversationRE.FindStringSubmatch(prompt); m != nil {
		conv = m[1]
	}
	if m := messagesRE.FindStringSubmatch(prompt); m != nil {
		text, _, _ = strings.Cut(m[2], "\n--- end "+m[1]+"\n")
	}

	// What the session remembers, kept on disk as Claude Code does.
	path := filepath.Join(stateDir, "session-"+session)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, prompt)
	f.Close()

	var extra strings.Builder
	words := strings.Fields(text)
	for i, w := range words {
		arg := ""
		if i+1 < len(words) {
			arg = words[i+1]
		}
		switch w {
		case "!hold": // until the test releases it
			for until := time.Now().Add(6 * time.Minute); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(stateDir, "release-"+arg)); err == nil {
					break
				}
			}
		case "!crash":
			os.Exit(3)
		case "!long":
			for n := range 200 {
				fmt.Fprintf(&extra, "\nline %03d of a long answer <&> é", n)
			}
		case "!share", "!app":
			page := conv + "-" + arg
			out := filepath.Join(dir, conv, "out")
			os.MkdirAll(out, 0o700)
			os.WriteFile(filepath.Join(out, "index.html"), []byte("<h1>page "+arg+"</h1>"), 0o600)
			if b, err := exec.Command("ap", "publish", out, "--name", page).CombinedOutput(); err != nil {
				return "publish failed: " + string(b)
			}
			args := []string{"share", page, "--conversation", conv}
			if w == "!app" {
				args = append(args, "--app", arg)
			}
			b, err := exec.Command("ap", args...).Output()
			if err != nil {
				return "share failed: " + err.Error()
			}
			extra.WriteString("\nlink: " + strings.TrimSpace(string(b)))
		}
	}

	seen, _ := os.ReadFile(path)
	tags := tagRE.FindAllString(string(seen), -1)
	slices.Sort(tags)
	return fmt.Sprintf("conversation %s knows %s.%s", conv, strings.Join(slices.Compact(tags), " "), extra.String())
}
