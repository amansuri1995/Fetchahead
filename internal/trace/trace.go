// Package trace reads agent traces from the formats Fetchahead understands
// and turns them into conversations of tool calls.
//
// Supported formats:
//   - tau-bench historical trajectories (JSON array of runs)
//   - Claude Code session logs (JSONL, one file per session)
//   - Fetchahead generic JSONL (one tool call per line; see docs/TRACE_FORMAT.md)
package trace

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Call is one tool call inside a conversation.
type Call struct {
	Tool    string
	Args    json.RawMessage // JSON object
	Result  []byte          // result payload: JSON or plain text
	IsError bool
	Start   time.Time // zero when the trace has no timing
	End     time.Time
	// B2B is true when the call followed the previous tool call with no
	// user turn in between ("back to back"), so it could have been started
	// while the model was still thinking.
	B2B bool
}

// Latency returns the call's duration, or 0 without timing.
func (c Call) Latency() time.Duration {
	if c.Start.IsZero() || c.End.IsZero() || c.End.Before(c.Start) {
		return 0
	}
	return c.End.Sub(c.Start)
}

// Conversation is a sequence of tool calls made by one agent run.
type Conversation struct {
	ID     string
	Format string
	Domain string // e.g. "retail" for tau-bench
	Model  string
	Task   string
	Calls  []Call
	// Start and End bound the conversation in time when known (from the
	// first user message to the last event).
	Start, End time.Time
}

// Timed reports whether the conversation has usable timing.
func (c *Conversation) Timed() bool {
	return !c.Start.IsZero() && c.End.After(c.Start)
}

// Format names.
const (
	FormatTauBench   = "tau-bench"
	FormatClaudeCode = "claude-code"
	FormatJSONL      = "jsonl"
)

// ReadFile reads a trace file, detecting its format unless format is set.
func ReadFile(path, format string) ([]Conversation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = Detect(path, data)
	}
	switch format {
	case FormatTauBench:
		return ReadTauBench(filepath.Base(path), data)
	case FormatClaudeCode:
		return ReadClaudeCode(filepath.Base(path), bytes.NewReader(data))
	case FormatJSONL:
		return ReadJSONL(bytes.NewReader(data))
	default:
		return nil, fmt.Errorf("trace: unknown format %q for %s", format, path)
	}
}

// Detect guesses a file's format from its name and first bytes.
func Detect(path string, data []byte) string {
	b := bytes.TrimSpace(data)
	if len(b) > 0 && b[0] == '[' {
		return FormatTauBench
	}
	line := b
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		line = b[:i]
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal(line, &probe) == nil {
		if _, ok := probe["tool"]; ok {
			return FormatJSONL
		}
		if _, ok := probe["sessionId"]; ok {
			return FormatClaudeCode
		}
		if _, ok := probe["type"]; ok {
			return FormatClaudeCode
		}
	}
	if strings.HasSuffix(path, ".jsonl") {
		return FormatClaudeCode
	}
	return ""
}

// Expand turns file and directory arguments into a sorted list of files.
// Directories are searched recursively for .json and .jsonl files.
func Expand(args []string) ([]string, error) {
	var out []string
	for _, a := range args {
		matches, err := filepath.Glob(a)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("trace: no such file: %s", a)
		}
		for _, m := range matches {
			st, err := os.Stat(m)
			if err != nil {
				return nil, err
			}
			if !st.IsDir() {
				out = append(out, m)
				continue
			}
			err = filepath.WalkDir(m, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() && (strings.HasSuffix(p, ".json") || strings.HasSuffix(p, ".jsonl")) {
					out = append(out, p)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// ---------------------------------------------------------------- tau-bench

// TauReadOnly lists the read-only tools of the tau-bench domains.
var TauReadOnly = map[string]map[string]bool{
	"retail": set("find_user_id_by_email", "find_user_id_by_name_zip", "get_user_details", "get_order_details",
		"get_product_details", "list_all_product_types", "calculate"),
	"airline": set("get_user_details", "get_reservation_details", "search_direct_flight", "search_onestop_flight",
		"list_all_airports", "calculate"),
}

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// tauSkip lists tau-bench tools that are not backend calls.
var tauSkip = set("think")

// ReadTauBench parses a tau-bench historical trajectories file. The domain
// and model are taken from the file name, e.g. "gpt-4o-retail.json".
func ReadTauBench(name string, data []byte) ([]Conversation, error) {
	domain := "airline"
	if strings.Contains(name, "retail") {
		domain = "retail"
	}
	model := strings.SplitN(name, "-"+domain, 2)[0]
	var runs []struct {
		TaskID json.RawMessage `json:"task_id"`
		Trial  json.RawMessage `json:"trial"`
		Traj   []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"traj"`
	}
	if err := json.Unmarshal(data, &runs); err != nil {
		return nil, fmt.Errorf("trace: tau-bench %s: %w", name, err)
	}
	out := make([]Conversation, 0, len(runs))
	for i, r := range runs {
		conv := Conversation{
			ID:     fmt.Sprintf("%s#%d", name, i),
			Format: FormatTauBench, Domain: domain, Model: model,
			Task: strings.Trim(string(r.TaskID), `"`),
		}
		pending := map[string]int{}
		userSince := false
		for _, m := range r.Traj {
			switch {
			case m.Role == "user":
				userSince = true
			case m.Role == "assistant" && len(m.ToolCalls) > 0:
				for _, tc := range m.ToolCalls {
					if tauSkip[tc.Function.Name] {
						continue
					}
					args := normalizeArgs(tc.Function.Arguments)
					conv.Calls = append(conv.Calls, Call{
						Tool: tc.Function.Name, Args: args,
						B2B: len(conv.Calls) > 0 && !userSince,
					})
					pending[tc.ID] = len(conv.Calls) - 1
				}
				userSince = false
			case m.Role == "tool":
				if idx, ok := pending[m.ToolCallID]; ok {
					delete(pending, m.ToolCallID)
					conv.Calls[idx].Result = textOf(m.Content)
					conv.Calls[idx].IsError = bytes.HasPrefix(conv.Calls[idx].Result, []byte("Error"))
				}
			}
		}
		out = append(out, conv)
	}
	return out, nil
}

// normalizeArgs accepts arguments given as a JSON object or as a JSON
// string holding an object (the OpenAI wire format).
func normalizeArgs(raw json.RawMessage) json.RawMessage {
	b := bytes.TrimSpace(raw)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) == nil {
			b = []byte(s)
		}
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return json.RawMessage("{}")
	}
	return json.RawMessage(b)
}

// textOf returns a JSON string's text, or the raw JSON otherwise.
func textOf(raw json.RawMessage) []byte {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []byte(s)
	}
	return []byte(raw)
}

// --------------------------------------------------------------- Claude Code

type ccRow struct {
	Type        string `json:"type"`
	Timestamp   string `json:"timestamp"`
	IsSidechain bool   `json:"isSidechain"`
	SessionID   string `json:"sessionId"`
	Message     struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type ccBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Text      string          `json:"text"`
}

// ClaudeCodeReadOnly lists Claude Code's built-in read-only tools.
var ClaudeCodeReadOnly = set("Read", "Grep", "Glob", "LS", "WebFetch", "WebSearch", "NotebookRead", "TodoRead", "BashOutput")

// ReadClaudeCode parses one Claude Code session log. Each user message
// that is not a tool result starts a new conversation (a "task").
func ReadClaudeCode(name string, r io.Reader) ([]Conversation, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	var out []Conversation
	var cur *Conversation
	type pend struct {
		idx int
	}
	pending := map[string]pend{}
	userSince := false
	n := 0
	flush := func() {
		if cur != nil && len(cur.Calls) > 0 {
			out = append(out, *cur)
		}
		cur = nil
		pending = map[string]pend{}
	}
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var row ccRow
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		if (row.Type != "user" && row.Type != "assistant") || row.Timestamp == "" || row.IsSidechain {
			continue
		}
		when, err := time.Parse(time.RFC3339Nano, row.Timestamp)
		if err != nil {
			continue
		}
		var blocks []ccBlock
		isText := false
		if len(row.Message.Content) > 0 && row.Message.Content[0] == '"' {
			isText = true
		} else if json.Unmarshal(row.Message.Content, &blocks) == nil {
			hasText, hasResult := false, false
			for _, b := range blocks {
				switch b.Type {
				case "text":
					hasText = true
				case "tool_result":
					hasResult = true
				}
			}
			isText = hasText && !hasResult
		}
		if row.Type == "user" && isText {
			flush()
			n++
			cur = &Conversation{ID: fmt.Sprintf("%s#%d", strings.TrimSuffix(name, ".jsonl"), n),
				Format: FormatClaudeCode, Start: when, End: when}
			userSince = true
			continue
		}
		if cur == nil {
			continue
		}
		if when.After(cur.End) {
			cur.End = when
		}
		for _, b := range blocks {
			switch {
			case row.Type == "assistant" && b.Type == "tool_use":
				cur.Calls = append(cur.Calls, Call{Tool: b.Name, Args: normalizeArgs(b.Input), Start: when,
					B2B: len(cur.Calls) > 0 && !userSince})
				pending[b.ID] = pend{len(cur.Calls) - 1}
				userSince = false
			case row.Type == "user" && b.Type == "tool_result":
				if p, ok := pending[b.ToolUseID]; ok {
					delete(pending, b.ToolUseID)
					c := &cur.Calls[p.idx]
					c.End = when
					c.IsError = b.IsError
					c.Result = ccResultText(b.Content)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flush()
	return out, nil
}

func ccResultText(raw json.RawMessage) []byte {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []byte(s)
	}
	var parts []ccBlock
	if json.Unmarshal(raw, &parts) == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				sb.WriteString(p.Text)
			}
		}
		return []byte(sb.String())
	}
	return nil
}

// --------------------------------------------------------------------- JSONL

// jsonlCall is one line of the generic format.
type jsonlCall struct {
	Conversation string          `json:"conversation"`
	Tool         string          `json:"tool"`
	Args         json.RawMessage `json:"args"`
	Result       json.RawMessage `json:"result"`
	IsError      bool            `json:"is_error"`
	Start        string          `json:"start"`
	End          string          `json:"end"`
	LatencyMS    *float64        `json:"latency_ms"`
	UserBefore   bool            `json:"user_turn_before"`
	ConvStart    string          `json:"conversation_start"`
	ConvEnd      string          `json:"conversation_end"`
}

// ReadJSONL parses the generic one-call-per-line format. Lines of the same
// conversation must appear in call order.
func ReadJSONL(r io.Reader) ([]Conversation, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	byID := map[string]*Conversation{}
	var order []string
	ln := 0
	for sc.Scan() {
		ln++
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var c jsonlCall
		if err := json.Unmarshal(line, &c); err != nil {
			return nil, fmt.Errorf("trace: jsonl line %d: %w", ln, err)
		}
		if c.Tool == "" {
			return nil, fmt.Errorf("trace: jsonl line %d: missing tool", ln)
		}
		if c.Conversation == "" {
			c.Conversation = "default"
		}
		conv, ok := byID[c.Conversation]
		if !ok {
			conv = &Conversation{ID: c.Conversation, Format: FormatJSONL}
			byID[c.Conversation] = conv
			order = append(order, c.Conversation)
		}
		call := Call{Tool: c.Tool, Args: normalizeArgs(c.Args), IsError: c.IsError,
			B2B: len(conv.Calls) > 0 && !c.UserBefore}
		if len(c.Result) > 0 {
			call.Result = textOf(c.Result)
		}
		var err error
		if c.Start != "" {
			if call.Start, err = time.Parse(time.RFC3339Nano, c.Start); err != nil {
				return nil, fmt.Errorf("trace: jsonl line %d: start: %w", ln, err)
			}
		}
		if c.End != "" {
			if call.End, err = time.Parse(time.RFC3339Nano, c.End); err != nil {
				return nil, fmt.Errorf("trace: jsonl line %d: end: %w", ln, err)
			}
		} else if c.LatencyMS != nil && !call.Start.IsZero() {
			call.End = call.Start.Add(time.Duration(*c.LatencyMS * float64(time.Millisecond)))
		}
		for _, p := range []struct {
			s   string
			dst *time.Time
		}{{c.ConvStart, &conv.Start}, {c.ConvEnd, &conv.End}} {
			if p.s != "" {
				t, err := time.Parse(time.RFC3339Nano, p.s)
				if err != nil {
					return nil, fmt.Errorf("trace: jsonl line %d: %w", ln, err)
				}
				*p.dst = t
			}
		}
		conv.Calls = append(conv.Calls, call)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make([]Conversation, 0, len(order))
	for _, id := range order {
		conv := byID[id]
		// Without explicit bounds, use the first call start and last call end.
		for _, c := range conv.Calls {
			if !c.Start.IsZero() && (conv.Start.IsZero() || c.Start.Before(conv.Start)) {
				conv.Start = c.Start
			}
			if !c.End.IsZero() && c.End.After(conv.End) {
				conv.End = c.End
			}
		}
		out = append(out, *conv)
	}
	return out, nil
}

// ErrNoCalls is returned when inputs contain no tool calls at all.
var ErrNoCalls = errors.New("trace: no tool calls found")
