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

func TestAgySummarizeBoardLines(t *testing.T) {
	w := &lineTee{tag: "t", cli: "agy"}
	step := `{"event":"step_update","step_update":{"conversation_id":"c1","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"\n","duration_seconds":2.8,"usage":{"input_tokens":2353,"output_tokens":38,"thinking_tokens":22,"cache_read_tokens":6983,"total_tokens":2391}}}`
	if got := w.summarize([]byte(step)); !strings.Contains(got, "agent_response done") || !strings.Contains(got, "ctx≈") || strings.Contains(got, "json(") {
		t.Fatalf("step_update render = %q", got)
	}
	if got := w.summarize([]byte(`{"event":"init","conversation_id":"c1","init":{"cwd":"/w"}}`)); got != "" {
		t.Fatalf("init must stay silent, got %q", got)
	}
	result := `{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"The output is: agy_probe_12345` + "`" + `","usage":{"input_tokens":11555,"output_tokens":130,"total_tokens":11685}}}`
	got := w.summarize([]byte(result))
	if !strings.Contains(got, "result success") || !strings.Contains(got, "agy_probe_12345") {
		t.Fatalf("result render = %q", got)
	}
	// ctx high-water follows the largest report (result 11685 > step 2391)
	if w.maxCtx != 11685 {
		t.Fatalf("maxCtx = %d, want 11685", w.maxCtx)
	}
	// boss screenshot regression: no raw json( dump for agy events
	if strings.Contains(got, "json({") {
		t.Fatalf("raw json dump leaked: %q", got)
	}
	// unknown events keep the generic path
	if got := w.summarize([]byte(`{"event":"future_thing","x":1}`)); !strings.Contains(got, "future_thing") {
		t.Fatalf("unknown event render = %q", got)
	}
}

func TestAgySummarizeResultEdgeShapes(t *testing.T) {
	w := &lineTee{tag: "t", cli: "agy"}
	// ① result without a response field
	noResp := `{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","usage":{"total_tokens":500}}}`
	var line string
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("no-response shape panicked: %v", r)
			}
		}()
		line = w.summarize([]byte(noResp))
	}()
	if !strings.Contains(line, "result success") || !strings.Contains(line, "ctx≈") {
		t.Fatalf("no-response render = %q", line)
	}
	// ② ERROR shape (non-string response field must also be tolerated)
	errShape := `{"event":"result","result":{"conversation_id":"c1","status":"ERROR","error":"boom","response":42}}`
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("error shape panicked: %v", r)
			}
		}()
		line = w.summarize([]byte(errShape))
	}()
	if !strings.Contains(line, "result error") {
		t.Fatalf("error render = %q", line)
	}
}
