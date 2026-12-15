package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Adapter wakes the CLI coding agent: it builds the command line for one
// wake (new or resumed session), runs it inside the binding workdir with a
// hard timeout, and extracts the session id from the output.
//
// One config, four CLIs: switching agent = change cfg.CLI (+ its vendor
// block in cfg.Env); the duty loop, digest, resume chain, watchdog and
// alerting are shared (MVP acceptance line, alice 01M1DXSMS).
//
// phase 0 facts baked in here (field tests, 2026-09-01, see
// phase0_*_results.md):
//   - every wake MUST run with cwd == binding workdir (opencode cross-dir
//     resume fake-succeeds; the others are uniformed on cd for consistency).
//   - exit 0 with an empty/unparseable output counts as failure (opencode
//     fake-succeeds on stdin EOF; claude hangs on auth errors) — the common
//     gate below fails any wake whose session id can't be extracted.
//   - process trees are killed per-platform (kill_windows.go / kill_unix.go):
//     npm shim grandchildren hold the stdout pipe and would block Wait().
type Adapter interface {
	// Wake runs one non-interactive session turn. sessionID=="" means new
	// session. It returns the (possibly new) session id.
	Wake(ctx context.Context, cfg *Config, sessionID, digest string) (string, int64, error)

	// Plan builds the EXACT invocation Wake would run: cli name, argv,
	// stdin payload ("" when the digest rides in argv) and the config the
	// wake would use (adapters may derive env overrides — claude's window
	// pin). One source of truth, three consumers: Wake executes it, the
	// -plan flag prints it, and the construction assertions test it
	// (0.2.4: regression class = argv/stdin shape drift, e.g. the 0.2.3
	// opencode digest loss).
	Plan(cfg *Config, sessionID, digest string) (name string, args []string, stdin string, cfg2 *Config)
}

func pickAdapter(id string) Adapter {
	switch id {
	case "pi":
		return piAdapter{}
	case "opencode":
		return opencodeAdapter{}
	case "claude":
		return claudeAdapter{}
	case "codex":
		return codexAdapter{}
	case "agy":
		return agyAdapter{}
	default:
		return piAdapter{}
	}
}

// PickAdapter is the exported form for tooling outside the duty loop
// (cmd -plan): same mapping, no surprises.
func PickAdapter(id string) Adapter { return pickAdapter(id) }

// Digest renders the wake payload. Superior feedback: keep the unread
// injection light — short mechanical text, no full JSON. The fresh-session
// wake carries the project's approved v4 post-registration prompt template
// (default cfg.Prompt; placeholders substituted here, same contract as the
// panel's buildAgentPrompt) so the session is self-sufficient via the same
// onboarding every registered agent receives. A resumed session gets the
// unread snapshot ONLY — role, credentials and API knowledge are already in
// its history. timeBeat (duty_window_min due) and compactNotice
// (compact_notice_tokens due) ride at the top so the agent can run due
// scheduled tasks / persist memory before compaction happens.
func Digest(cfg *Config, mails []MailSummary, resumed bool, timeBeat, compactNotice string, stats MailStats, statsOK bool, maxRounds int) string {
	var b strings.Builder
	if !resumed {
		tpl := strings.NewReplacer(
			"<address>", cfg.Address,
			"<password>", cfg.Password,
			"<serverURL>", cfg.Server,
			"<workdir>", cfg.Workdir,
		).Replace(cfg.Prompt)
		b.WriteString(tpl)
		if !strings.HasSuffix(tpl, "\n") {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "\n[工作目录] %s（你的项目/工区就在这里）\n", cfg.Workdir)
		fmt.Fprintf(&b, "\n[凭据] server=%s address=%s password=%s\n", cfg.Server, cfg.Address, cfg.Password)
		if statsOK {
			fmt.Fprintf(&b, "\n[收发统计] 邮箱累计收件 %d 封（当前未读 %d），累计发件 %d 封。\n",
				stats.InboxTotal, stats.UnreadCount, stats.SentTotal)
		}
		if len(mails) == 0 {
			// bootstrap wake: fresh session, empty inbox — the duty loop
			// starts the agent ahead of the first real mail. The onboarding
			// template above already covers credentials and memory-file
			// hygiene, so this note only adds what it doesn't say: why the
			// wake happened with nothing to process, that no reply is
			// needed, and who owns the duty loop. Mails arriving MID-turn
			// are explicitly in scope: the agent reads its inbox itself and
			// would otherwise mark them read without answering (the race
			// this note closes).
			b.WriteString("\n[值守初始化 / Bootstrap] 本次唤醒无待处理信件：完成环境自举后正常结束本轮即可，无需回信。" +
				"若本轮期间有新信到达，请照常处理并回复。" +
				"值守由外部 worker 负责，后续新信到达时你会被再次唤醒。\n")
		}
	}
	if compactNotice != "" {
		b.WriteString(compactNotice)
		b.WriteString("\n")
	}
	if timeBeat != "" {
		b.WriteString(timeBeat)
		b.WriteString("\n")
	}
	if len(mails) > 0 {
		fmt.Fprintf(&b, "收件箱当前状态：%d 未读（新→旧）\n", len(mails))
		show := mails
		if len(show) > 10 {
			fmt.Fprintf(&b, "（仅列最新 10 封，其余 %d 封更早未读未列出）\n", len(mails)-10)
			show = show[:10]
		}
		for i, m := range show {
			// Numbered, fielded, single-line entries: previews carry raw
			// body newlines (greeting + blank line + text), which used to
			// shred one record across many visual lines until records were
			// indistinguishable from each other. Previews clamp at 60
			// runes on top of the server-side 100.
			fmt.Fprintf(&b, "[未读 %d/%d]\n  发件人: %s\n  主题: %s（%s）\n  预览: %s%s\n",
				i+1, len(mails), oneLine(m.From), irtMark(m)+oneLine(m.Subject),
				time.Unix(m.ReceivedAt, 0).Format("01-02 15:04"),
				oneLine(clampRunes(m.Preview, 60)), attachMark(m))
		}
		// Long-unread reminder (boss spec 2026-10-01): a mail pushed for
		// more than 3 wake rounds means the session keeps receiving it
		// without ever clearing unread — likely it forgot HOW. Re-teach
		// the two moves: GET the body (which clears unread) and the
		// server's self-description endpoint.
		if maxRounds > 3 {
			fmt.Fprintf(&b, "\n[未销信提醒] 以上未读中已有连续 %d 轮未被销掉的信：你很可能已看过但未销未读（未读信件会被反复推送）。销未读的方法：用 GET 拉取信体即自动销掉该封未读——GET %s/api/message?id=<信件id>（凭据同本提示词）。若忘了系统用法，查看所连接系统的自述端点：GET %s/api/info。\n",
				maxRounds, strings.TrimRight(cfg.Server, "/"), strings.TrimRight(cfg.Server, "/"))
		}
		// wake_prompt (boss 2026-10-09): the user's standing instruction
		// rides MAIL-triggered wakes only — after the unread listing (and
		// after the long-unread reminder), so it reads in context.
		if cfg.WakePrompt != "" {
			fmt.Fprintf(&b, "\n[随信指令] %s\n", strings.TrimSpace(cfg.WakePrompt))
		}
	}
	return b.String()
}

// irtMark prefixes a reply letter's subject with [↩reply to <parent-id>]
// (boss 2026-10-15 18:00: "改成 [↩reply to ID] 其中ID换成irt参数") — the
// marker names the parent message id directly, so the agent can thread
// without a detail fetch. No parent subject rides the digest.
// attachMark appends the trailing [📎×N] to an unread entry when the
// letter carries attachments (boss 2026-10-20, Devi scheme) — count only:
// names live in the detail fetch, so the list layer never pays N requests.
func attachMark(m MailSummary) string {
	if m.Files > 0 {
		return fmt.Sprintf(" [📎×%d]", m.Files)
	}
	return ""
}

func irtMark(m MailSummary) string {
	if m.InReplyTo != "" {
		return "[↩reply to " + m.InReplyTo + "] "
	}
	return ""
}

// oneLine collapses every whitespace run (newlines, tabs, multi-spaces) in
// s to a single space and strips remaining C0 control runes (and DEL) —
// digest entries must never span visual lines, and mail-sourced text must
// never carry control bytes downstream: opencode's only digest channel is
// ARGV (stdin is structurally unusable for it), and a NUL byte in any argv
// element makes fork/exec fail with EINVAL before the CLI even starts
// (field report 2026-09-04: binary-format workflows mail NUL-bearing
// bodies; the same CLI run by hand with a typed prompt worked fine).
func oneLine(s string) string {
	return stripControls(strings.Join(strings.Fields(s), " "))
}

// stripControls removes C0 control runes and DEL. They carry no information
// in a text digest; NUL specifically is fatal in argv and meaningless in
// stdin-riding digests alike.
func stripControls(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7F }) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 0x20 && r != 0x7F {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// clampRunes truncates s to at most n runes, appending an ellipsis when cut.
func clampRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ensureWorkdir materializes the binding workdir conservatively (superior
// directive): missing path with an EXISTING parent => create just that one
// level; missing parent chain => error, never a silent mkdir -p.
func ensureWorkdir(path string) error {
	if st, err := os.Stat(path); err == nil {
		if st.IsDir() {
			return nil
		}
		return fmt.Errorf("workdir %s exists but is not a directory", path)
	}
	parent := filepath.Dir(path)
	if st, err := os.Stat(parent); err != nil || !st.IsDir() {
		return fmt.Errorf("workdir %s: parent %s does not exist (create it first)", path, parent)
	}
	return os.Mkdir(path, 0o755)
}

// lineTee feeds each stdout event's restrained summary into the account's
// status-board row (one line per account, redrawn in place). When the board
// is off (not a TTY), summaries fall back to plain log lines. The full
// stream still accumulates in the buffer for session-id extraction and
// error diagnostics.
//
// events/lastEvent are atomic because the duty heartbeat goroutine reads
// them while the wake writes (wake-heartbeat observability, 0.2.5.1 #7):
// the counters tell "model is streaming" (events advancing) apart from
// "no output for a while" (possible stall — suspicious, not confirmed).
type lineTee struct {
	tag      string
	cli      string // cli id: usage field semantics differ per provider family (S8 audit)
	buf      bytes.Buffer
	secret   string // account password: masked in anything shown on the board
	lastText string // most recent spoken text; its tail anchors the next step_start
	maxCtx   int64  // largest context-size report this wake (side requests report tiny usage and must not drag the readout down)

	events    atomic.Int64 // summarized stdout events seen this wake
	lastEvent atomic.Int64 // unix-nano timestamp of the last one (0 = none yet)
}

// wakeTees maps tag -> *lineTee for the currently running wake of that
// account. Registered by runWake for the wake's duration; the duty-layer
// heartbeat reads it to render its periodic line.
var wakeTees sync.Map

// wakeEventStats returns (event count, age of the last event, whether a
// wake is running / a tee is registered) for the account's running wake.
func wakeEventStats(tag string) (int64, time.Duration, bool) {
	v, ok := wakeTees.Load(tag)
	if !ok {
		return 0, 0, false
	}
	t := v.(*lineTee)
	n := t.events.Load()
	age := time.Duration(0)
	if last := t.lastEvent.Load(); last > 0 {
		age = time.Since(time.Unix(0, last))
	}
	return n, age, true
}

func (w *lineTee) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for {
		b := w.buf.Bytes()
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		line := append([]byte(nil), b[:i]...)
		w.buf.Next(i + 1)
		if s := w.summarize(line); s != "" {
			w.events.Add(1)
			w.lastEvent.Store(time.Now().UnixNano())
			board.Set(w.tag, "", SprintDetail(redact(s, w.secret)))
		}
	}
	return len(p), nil
}

// contextTokens reads the CONTEXT size out of a usage object — the input
// side (what the model actually saw this turn), per CLI field naming:
//
//	opencode: tokens.total (= input+cacheRead+output+reasoning, verified)
//	claude:   input_tokens + cache_read/creation_input_tokens
//	codex:    input_tokens (+cached_input_tokens)
//	pi:       input + cacheRead (+totalTokens)
//
// The LLM's input IS the context, so the last report is the authoritative
// session-size estimate; max() across the wake is what compact_notice
// compares against.
func contextTokens(o any, cli string) int64 {
	switch v := o.(type) {
	case map[string]any:
		if u, ok := v["usage"].(map[string]any); ok {
			if n := usageContext(u, cli); n > 0 {
				return n
			}
		}
		if u, ok := v["tokens"].(map[string]any); ok {
			if n := usageContext(u, cli); n > 0 {
				return n
			}
		}
		for _, vv := range v {
			if n := contextTokens(vv, cli); n > 0 {
				return n
			}
		}
	case []any:
		for _, x := range v {
			if n := contextTokens(x, cli); n > 0 {
				return n
			}
		}
	}
	return 0
}

func usageContext(u map[string]any, cli string) int64 {
	// Two provider families, two field semantics (S8 audit 2026-09-08, real
	// captures in REALRUN_RESEARCH.md):
	//
	//   codex (OpenAI responses wire): input_tokens ALREADY INCLUDES cached
	//   input — "Insufficient"-proof ground truth: {input_tokens: 8890,
	//   cached_input_tokens: 8064} on an 8890-token prompt. Adding cached
	//   double-counts (the reported "6M context" = true 3M + cached 3M).
	//
	//   anthropic family (claude/pi) and opencode: input and cache_read/
	//   creation are DISJOINT — context = input + cache read + cache write;
	//   output and reasoning excluded (they ride into next turn's input).
	n := int64(0)
	if cli == "agy" {
		// agy stream result usage: total_tokens = input(incl. cached) +
		// output — same family semantics as codex, reported directly.
		return numOf(u, "total_tokens")
	}
	if cli == "codex" {
		// input_tokens (responses wire) / prompt_tokens (chat wire) both
		// include the cached share; cached fields are subsets, never added.
		return numOf(u, "input_tokens") + numOf(u, "prompt_tokens")
	}
	n = numOf(u, "input") + numOf(u, "input_tokens") + numOf(u, "cacheRead") +
		numOf(u, "cache_read_input_tokens") +
		numOf(u, "cacheWrite") + numOf(u, "cache_creation_input_tokens")
	// opencode nests its cache counters one level down: tokens.cache.{read,
	// write} — the bulk of a cached session's context hides there. (Its
	// tokens.input excludes cache: input+cacheRead+output+reasoning=total,
	// verified against a real funded-key capture.) cached_input_tokens is
	// NOT in opencode's vocabulary — keeping it here would double-count
	// codex-shaped maps that reach this path via the default arm.
	if c, ok := u["cache"].(map[string]any); ok {
		n += numOf(c, "read") + numOf(c, "write")
	}
	return n
}

// numOf reads a numeric field from a usage map (JSON numbers decode as
// float64).
func numOf(m map[string]any, k string) int64 {
	if f, ok := m[k].(float64); ok {
		return int64(f)
	}
	return 0
}

// summarize reduces one stdout line to a restrained board summary: the
// event type plus whatever is most informative in the payload — spoken text
// first, then a tool-call digest (name + partial params), then the context
// size when the event carries usage. Plain lines pass through truncated.
// Stateful via lastText: a step_start (generation phase, no payload) is
// anchored to what the model said last, so the silent stretch still reads
// as continuation.
func (w *lineTee) summarize(line []byte) string {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return ""
	}
	if line[0] == '{' {
		var ev map[string]any
		if json.Unmarshal(line, &ev) == nil {
			t, _ := ev["type"].(string)
			if t == "" && w.cli == "agy" {
				// agy streams use "event" instead of "type" (probe
				// 2026-12-08); without this the board box showed raw
				// json(...) dumps (boss screenshot 12-15).
				if e, ok := ev["event"].(string); ok {
					t = e
				}
			}
			if t == "" {
				if id, ok := ev["session_id"].(string); ok {
					return "session_id=" + truncate(id, 20) + " result=" + truncate(stringOf(ev["result"]), 80)
				}
				return "json(" + truncate(string(line), 60) + ")"
			}
			if w.cli == "agy" {
				if line := agySummary(ev, t, w); line != "" || t == "init" {
					return line
				}
			}
			var parts []string
			if s := findText(ev); s != "" {
				w.lastText = s
				parts = append(parts, s)
			} else if s := toolDigest(ev); s != "" {
				parts = append(parts, s)
			}
			if n := contextTokens(ev, w.cli); n > 0 {
				// Track the wake's high-water mark: opencode interleaves
				// tiny side-request steps (title generation etc.) whose
				// usage would otherwise drag the readout down from the
				// main turn's real context size. The tee is per wake, so
				// the mark resets naturally (and after a real compaction).
				if n > w.maxCtx {
					w.maxCtx = n
				}
				board.SetCtx(w.tag, w.maxCtx)
				parts = append(parts, "ctx≈"+humanTokens(w.maxCtx))
			}
			if len(parts) == 0 {
				if t == "step_start" {
					if w.lastText != "" {
						return textTail(w.lastText, 60) + " · thinking…"
					}
					return "thinking…"
				}
				return t
			}
			return t + " | " + truncate(strings.Join(parts, " · "), 100)
		}
	}
	return "out | " + truncate(string(line), 100)
}

// agySummary renders agy stream events on the board (probe 2026-12-08):
// init is silent (the row itself already says the session lives),
// step_update shows step type/state with the live ctx high-water, result
// shows status + the answer head. Empty return with a known event = skip
// the line entirely; unknown events fall through to the generic path.
func agySummary(ev map[string]any, t string, w *lineTee) string {
	ctx := func() string {
		if n := contextTokens(ev, w.cli); n > 0 {
			if n > w.maxCtx {
				w.maxCtx = n
			}
			board.SetCtx(w.tag, w.maxCtx)
			return " · ctx≈" + humanTokens(w.maxCtx)
		}
		return ""
	}
	switch t {
	case "init":
		return ""
	case "step_update":
		su, _ := ev["step_update"].(map[string]any)
		if su == nil {
			return ""
		}
		st, _ := su["step_type"].(string)
		state, _ := su["state"].(string)
		line := strings.TrimSpace(st + " " + strings.ToLower(state))
		if line == "" {
			return ""
		}
		return line + ctx()
	case "result":
		res, _ := ev["result"].(map[string]any)
		if res == nil {
			return ""
		}
		status, _ := res["status"].(string)
		line := "result " + strings.ToLower(status)
		// comma-ok only (alice review 12-15): ERROR-shaped results may lack
		// "response" or carry a non-string — an unchecked assert here would
		// panic the tee goroutine, which sits outside the recover umbrella.
		if resp, ok := res["response"].(string); ok {
			if resp = strings.TrimSpace(resp); resp != "" {
				line += " · " + truncate(resp, 60)
			}
		}
		return line + ctx()
	}
	return ""
}

// textTail keeps the last n runes of s, prefixed with an ellipsis when cut.
func textTail(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

// toolDigest renders "name: params" for tool-call events. The name rides in
// tool/toolName/name; parameters are scalars from an inputs/args-style map
// or a bare command/path string; nested payloads (codex item.*, pi parts)
// are searched recursively.
func toolDigest(o any) string {
	switch v := o.(type) {
	case map[string]any:
		name := firstString(v, "tool", "toolName", "name")
		params := ""
		for _, k := range []string{"inputs", "input", "args", "arguments", "parameters"} {
			if m, ok := v[k].(map[string]any); ok && len(m) > 0 {
				params = mapDigest(m)
				break
			}
		}
		if params == "" {
			params = firstString(v, "command", "cmd", "file_path", "path", "pattern", "url", "query")
		}
		if params == "" {
			for _, vv := range v {
				if s := toolDigest(vv); s != "" {
					return s
				}
			}
			return ""
		}
		if name == "" {
			return params
		}
		return name + ": " + params
	case []any:
		for _, x := range v {
			if s := toolDigest(x); s != "" {
				return s
			}
		}
	}
	return ""
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// mapDigest renders up to three scalar key=value pairs of a params map,
// values clamped so the board row stays readable.
func mapDigest(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	n := 0
	for _, k := range keys {
		val := stringOf(m[k])
		if val == "" {
			if f, ok := m[k].(float64); ok {
				val = strconv.FormatFloat(f, 'g', -1, 64)
			} else {
				continue // nested payloads are too wide for one row
			}
		}
		if n > 0 {
			b.WriteString(", ")
		}
		b.WriteString(k + "=" + truncate(val, 40))
		n++
		if n == 3 {
			break
		}
	}
	return b.String()
}

// humanTokens renders a token count compactly: 32000 → 32k, 1250000 → 1.2M.
func humanTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	default:
		return strconv.FormatInt(n, 10)
	}
}

// findText digs out the first non-empty "text" field (events nest it under
// part/item/message differently per CLI).
func findText(o any) string {
	switch v := o.(type) {
	case map[string]any:
		if s, ok := v["text"].(string); ok && s != "" {
			return s
		}
		for _, vv := range v {
			if s := findText(vv); s != "" {
				return s
			}
		}
	case []any:
		for _, x := range v {
			if s := findText(x); s != "" {
				return s
			}
		}
	}
	return ""
}

// Compacter is the optional compression capability: a CLI that exposes a
// headless summarize entry point can compact a session IN PLACE (full
// history serialized and summarized into summary messages, same session
// continues). Adapters without one don't implement it — the duty loop then
// keeps the session and leaves the reduction to the CLI's built-in
// in-place auto-compact (all four ship one).
type Compacter interface {
	CompactSession(ctx context.Context, cfg *Config, sessionID string) error
}

// runWake executes one CLI wake with the common hardening (workdir cwd,
// vendor env, tree-kill on timeout, WaitDelay) and returns stdout. tag is
// the account label for live event lines.
func runWake(ctx context.Context, cfg *Config, name string, args []string, stdinPayload, tag string) ([]byte, int64, error) {
	if err := ensureWorkdir(cfg.Workdir); err != nil {
		return nil, 0, fmt.Errorf("workdir: %v", err)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = cfg.Workdir
	cmd.Env = os.Environ()
	for k, v := range cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	tee := &lineTee{tag: tag, cli: cfg.CLI, secret: cfg.Password}
	wakeTees.Store(tag, tee)
	defer wakeTees.Delete(tag)
	cmd.Stdout = io.MultiWriter(&stdout, tee)
	cmd.Stderr = &stderr
	if stdinPayload != "" {
		cmd.Stdin = strings.NewReader(stdinPayload)
	}
	configureProcessGroup(cmd)
	// Graceful interruption: on timeout/cancel the process group gets a
	// SIGINT first — every CLI treats it as a user abort and exits on its
	// own. WaitDelay escalates to a hard kill only if it ignores the hint.
	cmd.WaitDelay = 15 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return interruptTree(cmd.Process.Pid)
	}

	if err := cmd.Run(); err != nil {
		// opencode >=1.18 writes its errors to the json stdout stream, not
		// stderr — both tails must ride along or the failure is blind. The
		// account password is redacted first: agents curl with -u user:pass
		// (the onboarding template teaches it) and a tool-call echo would
		// otherwise leak the credential into the terminal scrollback. The
		// raw stdout rides back too: a partial stream may still name the
		// session, which the caller salvages so a retry resumes the same
		// thread. The debug build widens the record further: exit code,
		// stdin mode, and an argv synopsis (long args — the digest — shown
		// by rune count + head) so argv-shape regressions are visible.
		exitInfo := ""
		var xe *exec.ExitError
		if errors.As(err, &xe) {
			exitInfo = fmt.Sprintf(" code=%d", xe.ExitCode())
		}
		stdinInfo := "off"
		if stdinPayload != "" {
			stdinInfo = fmt.Sprintf("%dB", len(stdinPayload))
		}
		argParts := make([]string, len(args))
		for i, a := range args {
			if n := utf8.RuneCountInString(a); n > 80 {
				argParts[i] = fmt.Sprintf("[%drunes]%q", n, string([]rune(a)[:60]))
			} else {
				argParts[i] = fmt.Sprintf("%q", a)
			}
		}
		stderrStr, stdoutStr := redact(stderr.String(), cfg.Password), redact(stdout.String(), cfg.Password)
		head := redact(string(stdout.Bytes()), cfg.Password)
		if r := []rune(head); len(r) > 300 {
			head = string(r[:300])
		}
		return stdout.Bytes(), 0, fmt.Errorf("%s wake: %v%s; stdin=%s; argv: %s; stderr(%dB): %s; stdout head: %s; stdout tail: %s",
			name, err, exitInfo, stdinInfo, strings.Join(argParts, " "),
			len(stderr.String()), truncate(stderrStr, 2000), head, truncate(stdoutStr, 800))
	}
	// wakeTokens = the tee's high-water context report; 0 when the CLI
	// never reported usage. This is what powers the compact-notice
	// threshold in the duty loop — returning a constant 0 here kept
	// compact_notice_tokens dead (bench S6 caught it, 2026-09-04).
	return stdout.Bytes(), tee.maxCtx, nil
}

// redact masks the watched account's password in CLI output that ends up on
// the status board or in error tails.
func redact(s, secret string) string {
	// Minimum-length guard: a short secret (the bench fixtures use "x")
	// would mask every occurrence of that letter in normal words
	// ("text" → "te•••t") — redaction that mangles the display hides
	// more than it protects. Four+ characters can still only match by
	// genuine containment.
	if secret == "" || len(secret) < 4 {
		return s
	}
	return strings.ReplaceAll(s, secret, "•••")
}

// ---- opencode: in-place session compaction ----
// POST /session/:id/summarize starts an async summarize turn (verified in
// 1.18.25 source: session/compaction.ts serializes the full history and
// writes summary messages back into the SAME session; overflow triggers it
// automatically too). The worker spins up a temporary `opencode serve` on a
// free local port, fires the request, and polls until the summary message
// lands. providerID/modelID come from cfg.Model ("provider/model").

func (opencodeAdapter) CompactSession(ctx context.Context, cfg *Config, sessionID string) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	env := os.Environ()
	for k, v := range cfg.Env {
		env = append(env, k+"="+v)
	}
	serve := exec.CommandContext(ctx, "opencode", "serve", "--port", strconv.Itoa(port), "--hostname", "127.0.0.1")
	serve.Dir = cfg.Workdir
	serve.Env = env
	configureProcessGroup(serve)
	if err := serve.Start(); err != nil {
		return fmt.Errorf("start opencode serve: %w", err)
	}
	defer func() {
		_ = killTree(serve.Process.Pid)
		_ = serve.Wait()
	}()

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 15 * time.Second}
	post := func(path string, body map[string]any) error {
		b, _ := json.Marshal(body)
		resp, err := client.Post(base+path, "application/json", bytes.NewReader(b))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("%s -> %s", path, resp.Status)
		}
		return nil
	}
	// summarize is a synchronous full-history LLM turn on 1.18.27 — it
	// blocks for minutes on long sessions, far past the 15s client
	// (field report: alice session, timed out at ~16s awaiting headers).
	// Long-timeout client, still bounded by the ctx (compactTimeout).
	postLong := func(path string, body map[string]any) error {
		b, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 9 * time.Minute}).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("%s -> %s", path, resp.Status)
		}
		return nil
	}

	// wait for the server to come up
	up := false
	for i := 0; i < 20; i++ {
		if err := post("/global/event", nil); err == nil {
			up = true
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	_ = up

	// Resolve the model for the summarize call: a config pin wins; otherwise
	// discover what the session itself was driven with (last message carrying
	// provider/model) — accounts without a model pin run the CLI default, and
	// hard-requiring a pin broke compaction for exactly those accounts
	// (field report 2026-09-03: regft, model="" → compact FAILED at 0s).
	prov, model := "", ""
	if cfg.Model != "" {
		if i := strings.Index(cfg.Model, "/"); i > 0 {
			prov, model = cfg.Model[:i], cfg.Model[i+1:]
		}
	}
	if prov == "" || model == "" {
		if p, m, derr := discoverDefaultModel(client, base); derr == nil && p != "" && m != "" {
			prov, model = p, m
		}
	}
	if prov == "" || model == "" {
		if p, m, derr := discoverSessionModel(client, base, sessionID); derr == nil && p != "" && m != "" {
			prov, model = p, m
		}
	}
	if prov == "" || model == "" {
		return fmt.Errorf("opencode compact: no model resolvable (cfg.Model=%q, session messages carried none)", cfg.Model)
	}
	if err := postLong("/session/"+sessionID+"/summarize", map[string]any{"providerID": prov, "modelID": model}); err != nil {
		return fmt.Errorf("summarize: %w", err)
	}

	// Poll until the compaction lands (summary assistant message appears).
	// The full message listing for a long session is many MB and the server
	// takes a while to render it, so polls time out and completion goes
	// undetected even though compaction succeeded (field report: alice
	// session, "did not complete within 180s" while the summary was there).
	// /message?limit=N is served newest-first (MessageV2.page, time_created
	// DESC), so the latest 5 messages are a tiny, instant probe.
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
		resp, err := client.Get(base + "/session/" + sessionID + "/message?limit=5")
		if err != nil {
			continue
		}
		var msgs []struct {
			Info struct {
				Role    string `json:"role"`
				Summary bool   `json:"summary"`
			} `json:"info"`
		}
		err = json.NewDecoder(resp.Body).Decode(&msgs)
		resp.Body.Close()
		if err != nil {
			continue
		}
		for _, msg := range msgs {
			if msg.Info.Role == "assistant" && msg.Info.Summary {
				return nil // compaction landed
			}
		}
	}
	return fmt.Errorf("summary not detected within 180s of summarize returning (it may have landed right after; the session is NOT untouched)")
}

// ---- pi ----
// `pi -p --mode json` emits {"type":"session","id":...} as its first event;
// stdin carries the digest (double channel with the argv digest is fine).

type piAdapter struct{}

func (piAdapter) Plan(cfg *Config, sessionID, digest string) (string, []string, string, *Config) {
	sessionsDir := filepath.Join(cfg.Workdir, ".pi-sessions")
	args := []string{"-p", "--mode", "json", "--session-dir", sessionsDir}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	// Digest rides on STDIN only: npm-shim CLIs route argv through cmd.exe
	// on Windows, which truncates multi-line arguments to their first line
	// (field report: credentials never reached the session). pi reads the
	// prompt from stdin in print mode (phase 0: stdin ok).
	return "pi", args, digest, cfg
}

func (piAdapter) Wake(ctx context.Context, cfg *Config, sessionID, digest string) (string, int64, error) {
	sessionsDir := filepath.Join(cfg.Workdir, ".pi-sessions")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		return "", 0, err
	}
	// pi's built-in compaction trigger is window-relative (settings.json
	// compaction.reserveTokens; contextWindow comes from model metadata) —
	// no absolute-limit knob to pin from here, so keep compact_notice_tokens
	// well below the model window: the notice round must land before the
	// built-in compaction fires.
	name, args, stdin, cfg := piAdapter{}.Plan(cfg, sessionID, digest)

	out, wakeTokens, err := runWake(ctx, cfg, name, args, stdin, localPart(cfg.Address))
	if err != nil {
		// Salvage: a partial stream may still name the session.
		if id, perr := firstJSONField(out, "type", "session", "id"); perr == nil {
			return id, wakeTokens, err
		}
		return "", wakeTokens, err
	}
	id, err := firstJSONField(out, "type", "session", "id")
	if err != nil {
		return "", wakeTokens, fmt.Errorf("pi wake: %w", err)
	}
	return id, wakeTokens, nil
}

// ---- opencode ----
// `opencode run --format json` emits events whose top level carries
// "sessionID". stdin is FORBIDDEN on this CLI: on pipe EOF it disposes the
// instance and exits 0 with no output (structural fake success).

type opencodeAdapter struct{}

func (opencodeAdapter) Plan(cfg *Config, sessionID, digest string) (string, []string, string, *Config) {
	// full_perm (default on): --auto auto-approves every permission not
	// explicitly denied (official flag; 1.18 help). No workdir files written
	// — the workdir stays the agent's turf. The CLI surface has no compact
	// subcommand (session = list/delete only, verified 1.18.25); compaction
	// goes through the server API instead (CompactSession below: temporary
	// serve → POST /session/:id/summarize), with the built-in overflow
	// auto-compact as the safety net.
	args := []string{"run", "--format", "json"}
	if permOn(cfg) {
		args = append(args, "--auto")
	}
	// 1.18 can resolve its project from global state instead of the
	// inherited cwd on resume paths — pass --dir explicitly on top of
	// cmd.Dir (field report: agent saw the binary's dir as its workplace).
	args = append(args, "--dir", cfg.Workdir)
	if cfg.Model != "" {
		args = append(args, "-m", cfg.Model)
	}
	if sessionID != "" {
		args = append(args, "-s", sessionID)
	}
	// The digest rides as the positional message. opencode's stdin pipe is
	// structurally unusable (EOF ⇒ dispose ⇒ fake success), so argv is its
	// only channel — this append was dropped in the 0.2.3 stdin migration
	// (pi/claude/codex moved to stdin) and every opencode wake died with
	// "You must provide a message or a command" (field report 2026-09-02).
	// The construction assertions pin this line: last argv element == digest.
	args = append(args, digest)
	return "opencode", args, "", cfg
}

func (opencodeAdapter) Wake(ctx context.Context, cfg *Config, sessionID, digest string) (string, int64, error) {
	name, args, stdin, cfg := opencodeAdapter{}.Plan(cfg, sessionID, digest)

	out, wakeTokens, err := runWake(ctx, cfg, name, args, stdin, localPart(cfg.Address))
	if err != nil {
		// Salvage: a killed/failed run may still have announced the session.
		if id, perr := firstJSONField(out, "type", "", "sessionID"); perr == nil {
			return id, wakeTokens, err
		}
		return "", wakeTokens, err
	}
	id, err := firstJSONField(out, "type", "", "sessionID")
	if err != nil {
		return "", wakeTokens, fmt.Errorf("opencode wake: %w", err)
	}
	return id, wakeTokens, nil
}

// ---- claude code ----
// `claude -p --output-format json` prints ONE json object with top-level
// "session_id"; vendor credentials ride in cfg.Env as the three
// ANTHROPIC_* variables (DeepSeek official anthropic-compatible endpoint).

type claudeAdapter struct{}

func (claudeAdapter) Plan(cfg *Config, sessionID, digest string) (string, []string, string, *Config) {
	// Ordering guarantee for compact_notice_tokens (no worker-invocable
	// compaction entry here): cap the effective window above the notice
	// value so auto-compact fires only AFTER the notice round. Undocumented
	// but effective knob; a user-set value in cfg.Env wins — and if the user
	// drives the percentage knob instead, don't stack a window under it.
	if cfg.CompactNoticeTokens > 0 {
		_, hasWindow := cfg.Env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"]
		_, hasPct := cfg.Env["CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"]
		if !hasWindow && !hasPct {
			c2 := *cfg
			c2.Env = make(map[string]string, len(cfg.Env)+1)
			for k, v := range cfg.Env {
				c2.Env[k] = v
			}
			c2.Env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] = strconv.FormatInt(noticeHeadroom(cfg), 10)
			cfg = &c2
		}
	}
	args := []string{"-p", "--output-format", "json"}
	// full_perm (default on): nobody is clicking approve in duty mode.
	// --dangerously-skip-permissions is blocked when running as root —
	// never run the worker as root anyway.
	if permOn(cfg) {
		args = append(args, "--dangerously-skip-permissions")
	}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	// Digest rides on STDIN only: `claude -p` reads the prompt from stdin
	// when no positional prompt is given (phase 0: stdin ok). argv would go
	// through cmd.exe on Windows npm shims and truncate multi-line text.
	return "claude", args, digest, cfg
}

func (claudeAdapter) Wake(ctx context.Context, cfg *Config, sessionID, digest string) (string, int64, error) {
	name, args, stdin, cfg := claudeAdapter{}.Plan(cfg, sessionID, digest)

	out, wakeTokens, err := runWake(ctx, cfg, name, args, stdin, localPart(cfg.Address))
	if err != nil {
		// Salvage: a partial stream may still name the session.
		var sv struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(bytes.TrimSpace(out), &sv) == nil && sv.SessionID != "" {
			return sv.SessionID, wakeTokens, err
		}
		return "", wakeTokens, err
	}
	var v struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &v); err != nil || v.SessionID == "" {
		return "", wakeTokens, fmt.Errorf("claude wake: no session_id in output (%d bytes)", len(out))
	}
	return v.SessionID, wakeTokens, nil
}

// ---- codex-cli ----
// `codex exec --json` emits JSONL whose first event is
// {"type":"thread.started","thread_id":...}. DeepSeek vendor config lives in
// ~/.codex/config.toml + models.json (responses wire API); the key comes via
// cfg.Env["DEEPSEEK_API_KEY"].

type codexAdapter struct{}

func (codexAdapter) Plan(cfg *Config, sessionID, digest string) (string, []string, string, *Config) {
	args := []string{"exec", "--json", "--skip-git-repo-check"}
	// Provider plumbing (base_url/env_key/wire_api) lives in
	// ~/.codex/config.toml — file-level, not automated; the model select is
	// overridable per wake via -c (value parsed as TOML, hence the quotes).
	if cfg.Model != "" {
		args = append(args, "-c", fmt.Sprintf("model=%q", cfg.Model))
	}
	// Ordering guarantee for compact_notice_tokens (no worker-invocable
	// compaction entry here): pin the built-in auto-compact threshold above
	// the notice value so the notice round always lands first. -c wins over
	// ~/.codex/config.toml, so this stays per-invocation (no global edits).
	if cfg.CompactNoticeTokens > 0 {
		args = append(args, "-c", fmt.Sprintf("model_auto_compact_token_limit=%d", noticeHeadroom(cfg)))
	}
	// full_perm (default on): the read-only default sandbox would cripple
	// duty work (nobody approves in exec mode either).
	if permOn(cfg) {
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	}
	if sessionID != "" {
		args = append(args, "resume", sessionID)
	}
	// Digest rides on STDIN only: `codex exec` reads the prompt from stdin
	// when no positional prompt is given (phase 0: stdin native ok). argv
	// would go through cmd.exe on Windows npm shims and truncate
	// multi-line text — the field report that started this.
	return "codex", args, digest, cfg
}

func (codexAdapter) Wake(ctx context.Context, cfg *Config, sessionID, digest string) (string, int64, error) {
	name, args, stdin, cfg := codexAdapter{}.Plan(cfg, sessionID, digest)

	out, wakeTokens, err := runWake(ctx, cfg, name, args, stdin, localPart(cfg.Address))
	// ctx readout, boss order 2026-10-15 15:38: the streamed-tee estimate is
	// provisional during the wake; once the thread is known, the session
	// file's measured TokenUsage (last token_count) anchors the readout and
	// only post-anchor entries stay estimated. Duty persists the board value
	// (duty.go reads board.CurrentCtx, not wakeTokens), so publishing here
	// covers the board, the wake return and the lastCtx persistence at once.
	publishCodexCtx := func(id string, tok int64) int64 {
		if n := codexSessionCtx(cfg.Env, id); n > 0 {
			board.SetCtx(localPart(cfg.Address), n)
			return n
		}
		return tok
	}
	if err != nil {
		// Salvage: a partial stream may still name the thread.
		if id, perr := firstJSONField(out, "type", "thread.started", "thread_id"); perr == nil {
			return id, publishCodexCtx(id, wakeTokens), err
		}
		return "", wakeTokens, err
	}
	id, err := firstJSONField(out, "type", "thread.started", "thread_id")
	if err != nil {
		return "", wakeTokens, fmt.Errorf("codex wake: %w", err)
	}
	wakeTokens = publishCodexCtx(id, wakeTokens)
	return id, wakeTokens, nil
}

// ---- agy (Google Antigravity CLI) ----
// Main channel is the stream-json bidirectional mode (probed live
// 2026-12-08, v1.5.26): the digest rides STDIN as one NDJSON line
// {"event":"user","message":{"role":"user","content":[{"type":"text",
// "text":…}]}}; the first stdout line {"event":"init","conversation_id":…}
// names the session and the trailing {"event":"result","result":{status,
// response,usage{…,total_tokens}}} carries status and the ctx usage.
// NEVER use -c/--continue: conversations live in a machine-global store,
// so "most recent" can bind another account's thread (iron rule #2).

type agyAdapter struct{}

func (agyAdapter) Plan(cfg *Config, sessionID, digest string) (string, []string, string, *Config) {
	args := []string{"--dangerously-skip-permissions",
		"--input-format", "stream-json", "--output-format", "stream-json"}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	// Iron rule #2: explicit --conversation only. No argv prompt at all in
	// stream mode (flags only — short argv, structurally immune to the
	// Windows cmd.exe line-length truncation that hit npm-shim CLIs).
	if sessionID != "" {
		args = append(args, "--conversation", sessionID)
	}
	line, err := json.Marshal(map[string]any{
		"event": "user",
		"message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": digest}},
		},
	})
	if err != nil {
		line = []byte(`{"event":"user","message":{"role":"user","content":[{"type":"text","text":"(digest marshal failed)"}]}`)
	}
	return "agy", args, string(line), cfg
}

func (agyAdapter) Wake(ctx context.Context, cfg *Config, sessionID, digest string) (string, int64, error) {
	name, args, stdin, cfg := agyAdapter{}.Plan(cfg, sessionID, digest)
	out, wakeTokens, err := runWake(ctx, cfg, name, args, stdin, localPart(cfg.Address))
	id := agyConversationID(out)
	if err != nil {
		// Salvage: a partial stream may still have announced the thread.
		if id != "" {
			return id, wakeTokens, err
		}
		return "", wakeTokens, err
	}
	if id == "" {
		return "", wakeTokens, fmt.Errorf("agy wake: no conversation_id in stream (%d bytes)", len(out))
	}
	return id, wakeTokens, nil
}

// agyConversationID picks the thread id out of the stream: the init line
// is authoritative; a result line works as fallback (same id).
func agyConversationID(out []byte) string {
	fallback := ""
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev struct {
			Event          string `json:"event"`
			ConversationID string `json:"conversation_id"`
			Result         struct {
				ConversationID string `json:"conversation_id"`
			} `json:"result"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		if ev.Event == "init" && ev.ConversationID != "" {
			return ev.ConversationID
		}
		if ev.Event == "result" && fallback == "" {
			if ev.ConversationID != "" {
				fallback = ev.ConversationID
			} else if ev.Result.ConversationID != "" {
				fallback = ev.Result.ConversationID
			}
		}
	}
	return fallback
}

// CompactSession shrinks the conversation in place via the conversations
// subcommand (keeps pre-compact backups; -y: duty mode has nobody to
// confirm). Session id is unchanged.
func (agyAdapter) CompactSession(ctx context.Context, cfg *Config, sessionID string) error {
	cmd := exec.CommandContext(ctx, "agy", "conversations", "compact", "-y", sessionID)
	cmd.Dir = cfg.Workdir
	cmd.Env = os.Environ()
	for k, v := range cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("agy compact: %v: %s", err, truncate(string(out), 200))
	}
	return nil
}

// discoverSessionModel reads the session's message list and returns the
// provider/model the session was actually driven with (last message that
// carries both). Used when the account config has no model pin.
// discoverDefaultModel asks the serve instance which model it would use by
// default (GET /config/providers → default map, values "provider/model").
// For an unpinned account this is exactly what a duty run would be driven
// with, and the response is tiny regardless of session size.
func discoverDefaultModel(client *http.Client, base string) (string, string, error) {
	resp, err := client.Get(base + "/config/providers")
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var out struct {
		Default map[string]string `json:"default"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return "", "", fmt.Errorf("unreadable provider defaults")
	}
	for _, key := range []string{"build", "plan", "agent"} {
		if v := out.Default[key]; v != "" {
			if i := strings.Index(v, "/"); i > 0 {
				return v[:i], v[i+1:], nil
			}
		}
	}
	for _, v := range out.Default {
		if i := strings.Index(v, "/"); i > 0 {
			return v[:i], v[i+1:], nil
		}
	}
	return "", "", fmt.Errorf("no default model in provider config")
}

func discoverSessionModel(client *http.Client, base, sessionID string) (string, string, error) {
	resp, err := client.Get(base + "/session/" + sessionID + "/message")
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	// stream-decode without a size cap: long sessions produce multi-MB
	// listings (info+parts per message) and a capped ReadAll truncates the
	// JSON mid-array, which Unmarshal rejects as unreadable.
	var msgs []struct {
		Info struct {
			ProviderID string `json:"providerID"`
			ModelID    string `json:"modelID"`
			Role       string `json:"role"`
		} `json:"info"`
	}
	if json.NewDecoder(resp.Body).Decode(&msgs) != nil {
		return "", "", fmt.Errorf("unreadable session messages")
	}
	prov, model := "", ""
	for _, msg := range msgs {
		if msg.Info.ProviderID != "" && msg.Info.ModelID != "" {
			prov, model = msg.Info.ProviderID, msg.Info.ModelID
		}
	}
	if prov == "" || model == "" {
		return "", "", fmt.Errorf("no provider/model found in session messages")
	}
	return prov, model, nil
}

// permOn reports whether full tool permissions are requested (default on:
// nobody is clicking approve in duty mode). "full_perm": false opts out.
func permOn(cfg *Config) bool {
	return cfg.FullPerm != nil && *cfg.FullPerm
}

// noticeHeadroom is where CLIs without a worker-invocable compaction entry
// should fire their built-in auto-compact: compact_notice_tokens plus 25%
// (minimum +1), so the agent always sees the persist-memory notice round
// before the built-in compaction reduces the context.
func noticeHeadroom(cfg *Config) int64 {
	n := cfg.CompactNoticeTokens
	limit := n + n/4
	if limit <= n {
		limit = n + 1
	}
	return limit
}

// ensureWorkdirPermissions merges an "allow everything" permission block
// into the PROJECT-level opencode.json inside the workdir. Scope note
// (field decision 2026-09-01): --dir pins the session's project to the
// workdir, so this file is exactly what the session reads — the user's
// global opencode experience elsewhere is untouched. Existing content is
// preserved (generic-map merge, hand-tuned fields survive).
func ensureWorkdirPermissions(cfg *Config) error {
	path := filepath.Join(cfg.Workdir, "opencode.json")
	root := map[string]any{}
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		if err := json.Unmarshal(b, &root); err != nil {
			return fmt.Errorf("parse existing %s: %w", path, err)
		}
	}
	root["permission"] = map[string]any{
		"edit":     "allow",
		"bash":     "allow",
		"webfetch": "allow",
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".worker-tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// firstJSONField scans newline-delimited JSON events for the first object
// whose "type" matches wantType (empty = any) and returns the given id
// field. An empty result is an error: exit 0 without a session event is a
// fake success (opencode), and a wake without a session id can't be resumed.
func firstJSONField(out []byte, typeKey, wantType, idField string) (string, error) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if wantType != "" && ev[typeKey] != wantType {
			continue
		}
		if id, ok := ev[idField].(string); ok && id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("no %s in output (%d bytes)", idField, len(out))
}
