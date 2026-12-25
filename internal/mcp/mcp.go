// Package mcp holds the small part of the Model Context Protocol that
// Fetchahead needs to understand: JSON-RPC envelopes, tools/call and
// tools/list payloads, and responses delivered either as plain JSON or as a
// Server-Sent Events stream (Streamable HTTP transport).
//
// Everything else in MCP passes through Fetchahead untouched.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"
)

// Method names Fetchahead looks at.
const (
	MethodToolsCall = "tools/call"
	MethodToolsList = "tools/list"
)

// Request is a JSON-RPC request or notification.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification reports whether the message has no id.
func (r *Request) IsNotification() bool { return len(r.ID) == 0 || string(r.ID) == "null" }

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Response is a JSON-RPC response.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ToolCallParams are the params of tools/call. Meta keeps _meta as sent.
type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// ParseRequest decodes a single JSON-RPC message. Batches (JSON arrays) are
// reported with ErrBatch so the caller can pass them through untouched.
func ParseRequest(body []byte) (*Request, error) {
	b := bytes.TrimSpace(body)
	if len(b) == 0 {
		return nil, errors.New("mcp: empty body")
	}
	if b[0] == '[' {
		return nil, ErrBatch
	}
	var r Request
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	if r.Method == "" {
		return nil, errors.New("mcp: not a request")
	}
	return &r, nil
}

// ErrBatch marks a JSON-RPC batch, which Fetchahead never intercepts.
var ErrBatch = errors.New("mcp: batch request")

// ToolCall extracts tools/call params.
func (r *Request) ToolCall() (*ToolCallParams, error) {
	var p ToolCallParams
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return nil, fmt.Errorf("mcp: tools/call params: %w", err)
	}
	if p.Name == "" {
		return nil, errors.New("mcp: tools/call without a tool name")
	}
	return &p, nil
}

// TraceID returns the W3C trace id from params._meta.traceparent, if any
// (MCP SEP-414). It returns "" when absent or malformed.
func TraceID(meta json.RawMessage) string {
	if len(meta) == 0 {
		return ""
	}
	var m struct {
		TraceParent string `json:"traceparent"`
	}
	if json.Unmarshal(meta, &m) != nil {
		return ""
	}
	// version-traceid-parentid-flags, trace id is 32 hex characters.
	parts := strings.Split(m.TraceParent, "-")
	if len(parts) != 4 || len(parts[1]) != 32 || parts[1] == strings.Repeat("0", 32) {
		return ""
	}
	return parts[1]
}

// ToolResult is the subset of CallToolResult Fetchahead inspects.
type ToolResult struct {
	IsError           bool            `json:"isError,omitempty"`
	ResultType        string          `json:"resultType,omitempty"`
	Content           []ContentItem   `json:"content,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
}

// ContentItem is one entry of a tool result's content array.
type ContentItem struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Cacheable reports whether a tools/call response may ever be served to a
// later caller: it must be a success, not an error result, and not a
// request for more input (MCP 2026-07-28 "input_required").
func Cacheable(resp *Response) bool {
	if resp == nil || resp.Error != nil || len(resp.Result) == 0 {
		return false
	}
	var tr ToolResult
	if err := json.Unmarshal(resp.Result, &tr); err != nil {
		return false
	}
	if tr.IsError {
		return false
	}
	if tr.ResultType != "" && tr.ResultType != "complete" {
		return false
	}
	return true
}

// ResultPayload returns the JSON the predictor learns from: the structured
// content when present, otherwise the text content joined together. The
// text is returned as-is; callers decide whether it parses as JSON.
func ResultPayload(result json.RawMessage) []byte {
	var tr ToolResult
	if err := json.Unmarshal(result, &tr); err != nil {
		return nil
	}
	if len(tr.StructuredContent) > 0 && string(tr.StructuredContent) != "null" {
		return tr.StructuredContent
	}
	var sb strings.Builder
	for _, c := range tr.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return []byte(sb.String())
}

// ToolInfo is what tools/list tells us about one tool.
type ToolInfo struct {
	Name        string `json:"name"`
	Annotations *struct {
		ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
		DestructiveHint *bool `json:"destructiveHint,omitempty"`
	} `json:"annotations,omitempty"`
}

// ReadOnlyHint returns the server's read-only hint, if it gave one.
func (t ToolInfo) ReadOnlyHint() (bool, bool) {
	if t.Annotations == nil || t.Annotations.ReadOnlyHint == nil {
		return false, false
	}
	return *t.Annotations.ReadOnlyHint, true
}

// ParseToolsList decodes a tools/list result.
func ParseToolsList(result json.RawMessage) ([]ToolInfo, error) {
	var r struct {
		Tools []ToolInfo `json:"tools"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		return nil, err
	}
	return r.Tools, nil
}

// IsEventStream reports whether a Content-Type is text/event-stream.
func IsEventStream(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "text/event-stream"
}

// IsJSON reports whether a Content-Type is application/json.
func IsJSON(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "application/json"
}

// FindResponse finds the JSON-RPC response with the given id in a response
// body, which may be plain JSON or an SSE stream holding several messages.
func FindResponse(contentType string, body []byte, id json.RawMessage) (*Response, error) {
	if IsEventStream(contentType) {
		var found *Response
		err := ScanEvents(bytes.NewReader(body), func(data []byte) bool {
			if r := matchResponse(data, id); r != nil {
				found = r
				return false
			}
			return true
		})
		if err != nil && found == nil {
			return nil, err
		}
		if found == nil {
			return nil, errors.New("mcp: response not found in event stream")
		}
		return found, nil
	}
	if r := matchResponse(body, id); r != nil {
		return r, nil
	}
	return nil, errors.New("mcp: body is not the expected JSON-RPC response")
}

func matchResponse(data []byte, id json.RawMessage) *Response {
	var r Response
	if err := json.Unmarshal(bytes.TrimSpace(data), &r); err != nil {
		return nil
	}
	if r.Result == nil && r.Error == nil {
		return nil // a request or notification sent by the server
	}
	if !SameID(r.ID, id) {
		return nil
	}
	return &r
}

// SameID compares JSON-RPC ids by value ("1" and 1 differ, as in JSON-RPC).
func SameID(a, b json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
}

// ScanEvents calls fn with the data of each SSE event until fn returns
// false or the stream ends. Multi-line data fields are joined with "\n".
func ScanEvents(r io.Reader, fn func(data []byte) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var data bytes.Buffer
	has := false
	flush := func() bool {
		if !has {
			return true
		}
		cont := fn(data.Bytes())
		data.Reset()
		has = false
		return cont
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if !flush() {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		if field == "data" {
			if has {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			has = true
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	flush()
	return nil
}

// EncodeResponse builds a JSON-RPC success response body.
func EncodeResponse(id, result json.RawMessage) []byte {
	b, _ := json.Marshal(Response{JSONRPC: "2.0", ID: id, Result: result})
	return b
}
