package worker

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgyPlanStreamShape(t *testing.T) {
	cfg := &Config{Address: "a@x", Server: "http://s", Workdir: "/w"}
	name, args, stdin, _ := agyAdapter{}.Plan(cfg, "", "the digest")
	if name != "agy" {
		t.Fatalf("cli = %q", name)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--dangerously-skip-permissions",
		"--input-format stream-json",
		"--output-format stream-json",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("argv missing %q: %s", want, joined)
		}
	}
	for _, banned := range []string{"-c ", " --continue", "--print"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("iron rule: argv must never carry %q: %s", banned, joined)
		}
	}
	// stdin is one valid NDJSON line, event=user, digest embedded
	if strings.Contains(stdin, "\n") {
		t.Fatalf("stdin must be a single NDJSON line: %q", stdin)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(stdin), &line); err != nil {
		t.Fatalf("stdin not valid JSON: %v", err)
	}
	if line["event"] != "user" {
		t.Fatalf("event = %v, want user", line["event"])
	}
	if !strings.Contains(stdin, "the digest") {
		t.Fatalf("digest not embedded: %q", stdin)
	}
}

func TestAgyPlanResumeExplicitOnly(t *testing.T) {
	cfg := &Config{Address: "a@x", Server: "http://s", Workdir: "/w", Model: "gemini-x"}
	_, args, _, _ := agyAdapter{}.Plan(cfg, "01M9THREADID", "d")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--conversation 01M9THREADID") {
		t.Fatalf("resume must be explicit --conversation <id>: %s", joined)
	}
	if !strings.Contains(joined, "--model gemini-x") {
		t.Fatalf("model pin missing: %s", joined)
	}
	// fresh session: no --conversation, no -c fallback
	_, args2, _, _ := agyAdapter{}.Plan(cfg, "", "d")
	if strings.Contains(strings.Join(args2, " "), "--conversation") {
		t.Fatalf("fresh session must not resume: %s", strings.Join(args2, " "))
	}
}

func TestAgyConversationID(t *testing.T) {
	init := `{"event":"init","conversation_id":"01M9AAA","init":{"cwd":"/w"}}`
	result := `{"event":"result","result":{"conversation_id":"01M9AAA","status":"SUCCESS","response":"ok","usage":{"input_tokens":100,"output_tokens":5,"total_tokens":105}}}`
	if got := agyConversationID([]byte(init + "\n" + result + "\n")); got != "01M9AAA" {
		t.Fatalf("init-first = %q", got)
	}
	if got := agyConversationID([]byte(result + "\n")); got != "01M9AAA" {
		t.Fatalf("result-fallback = %q", got)
	}
	if got := agyConversationID([]byte("not json\n\x1b[1mbanner\n")); got != "" {
		t.Fatalf("garbage = %q, want empty", got)
	}
}

func TestUsageContextAgyTotal(t *testing.T) {
	u := map[string]any{
		"input_tokens":      float64(11435),
		"output_tokens":     float64(63),
		"cache_read_tokens": float64(7077),
		"total_tokens":      float64(11498),
	}
	if got := usageContext(u, "agy"); got != 11498 {
		t.Fatalf("agy ctx = %d, want total 11498 (input+output)", got)
	}
}

func TestAgyDigestEscaping(t *testing.T) {
	cfg := &Config{Address: "a@x", Server: "http://s", Workdir: "/w"}
	nasty := "line1\nline2 \"quoted\" \x1b[31mred\tx"
	_, _, stdin, _ := agyAdapter{}.Plan(cfg, "", nasty)
	if strings.Contains(stdin, "\n") {
		t.Fatalf("raw newline leaked into NDJSON line")
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(stdin), &line); err != nil {
		t.Fatalf("escaped digest broke JSON: %v", err)
	}
	msg := line["message"].(map[string]any)
	content := msg["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if text != nasty {
		t.Fatalf("digest round-trip mismatch")
	}
}
