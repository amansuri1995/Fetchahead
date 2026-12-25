package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// backend is what the two tools call. The tests swap in a fake Wikipedia.
type backend interface {
	Search(ctx context.Context, query string) ([]SearchResult, error)
	Fetch(ctx context.Context, id string) (Document, error)
}

// SearchResult follows the search/fetch shape ChatGPT expects.
type SearchResult struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Document is what fetch returns for one search result.
type Document struct {
	ID       string            `json:"id"`
	Title    string            `json:"title"`
	Text     string            `json:"text"`
	URL      string            `json:"url"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

type server struct {
	backend      backend
	extraLatency time.Duration
	track        *tracker
}

func newServer(b backend) *server {
	return &server{backend: b, track: newTracker()}
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const maxBody = 1 << 20

// Versions this server answers initialize with. It also accepts tools/list
// and tools/call without initialize, as MCP's 2026-07-28 version does.
var supportedVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}

const defaultVersion = "2025-06-18"

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{Code: -32700, Message: "request too large or unreadable"}})
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{Code: -32600, Message: "batches are not supported"}})
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Method == "" {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		// A notification: nothing to answer.
		w.WriteHeader(http.StatusAccepted)
		return
	}

	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = initializeResult(req.Params)
		w.Header().Set("Mcp-Session-Id", newSessionID())
	case "ping":
		resp.Result = struct{}{}
	case "tools/list":
		resp.Result = map[string]any{"tools": toolList()}
	case "tools/call":
		result, rerr := s.call(r.Context(), conversationKey(r), r.Header.Get("Fetchahead-Early") != "", req.Params)
		if rerr != nil {
			resp.Error = rerr
		} else {
			resp.Result = result
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found"}
	}
	writeRPC(w, resp)
}

func writeRPC(w http.ResponseWriter, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func initializeResult(params json.RawMessage) any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	v := defaultVersion
	for _, sv := range supportedVersions {
		if p.ProtocolVersion == sv {
			v = sv
		}
	}
	return map[string]any{
		"protocolVersion": v,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "fetchahead-research", "version": version},
		"instructions":    "Search Wikipedia with search, then read a result in full with fetch, passing the id from the search results.",
	}
}

// conversationKey names the conversation a call belongs to, for the rank
// log only: the Fetchahead header if the agent sends one, else the MCP
// session the server handed out. Empty when neither is present.
func conversationKey(r *http.Request) string {
	if v := r.Header.Get("Fetchahead-Conversation"); v != "" {
		return "h:" + v
	}
	if v := r.Header.Get("Mcp-Session-Id"); v != "" {
		return "s:" + v
	}
	return ""
}

func newSessionID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func str(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func object(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func toolList() []any {
	readOnly := map[string]any{"readOnlyHint": true, "openWorldHint": true}
	result := object(map[string]any{
		"id":    str("Pass this to fetch to read the article"),
		"title": str("Article title"),
		"url":   str("Canonical URL, for citation"),
	}, "id", "title", "url")
	return []any{
		map[string]any{
			"name":        "search",
			"title":       "Search Wikipedia",
			"description": "Search Wikipedia. Returns results with an id, a title and a URL. To read one in full, pass its id to fetch.",
			"inputSchema": object(map[string]any{"query": str("What to search for")}, "query"),
			"outputSchema": object(map[string]any{
				"results": map[string]any{"type": "array", "items": result},
			}, "results"),
			"annotations": readOnly,
		},
		map[string]any{
			"name":        "fetch",
			"title":       "Read a Wikipedia article",
			"description": "Read the full text of a search result. Pass the id exactly as search returned it.",
			"inputSchema": object(map[string]any{"id": str("The id of a search result")}, "id"),
			"outputSchema": object(map[string]any{
				"id":       str("The id that was fetched"),
				"title":    str("Article title"),
				"text":     str("Plain text of the article"),
				"url":      str("Canonical URL, for citation"),
				"metadata": map[string]any{"type": "object"},
			}, "id", "title", "text", "url"),
			"annotations": readOnly,
		},
	}
}

// call runs one tool. early marks calls Fetchahead makes ahead of the
// agent: the rank log keeps them apart, so they never count as the agent's.
func (s *server) call(ctx context.Context, conv string, early bool, params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	if p.Name != "search" && p.Name != "fetch" {
		return nil, &rpcError{Code: -32602, Message: "unknown tool: " + p.Name}
	}
	arrived := time.Now()
	if s.extraLatency > 0 {
		select {
		case <-time.After(s.extraLatency):
		case <-ctx.Done():
			return toolError("cancelled"), nil
		}
	}
	switch p.Name {
	case "search":
		var a struct {
			Query string `json:"query"`
		}
		if json.Unmarshal(p.Arguments, &a) != nil || strings.TrimSpace(a.Query) == "" {
			return toolError("search needs a non-empty query"), nil
		}
		start := time.Now()
		rs, err := s.backend.Search(ctx, a.Query)
		if err != nil {
			return toolError("search failed: " + err.Error()), nil
		}
		if rs == nil {
			rs = []SearchResult{}
		}
		s.track.search(conv, rs, early, time.Since(start))
		return toolResult(map[string]any{"results": rs}), nil
	default:
		var a struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(p.Arguments, &a) != nil || a.ID == "" {
			return toolError("fetch needs the id of a search result"), nil
		}
		start := time.Now()
		d, err := s.backend.Fetch(ctx, a.ID)
		if err != nil {
			return toolError("fetch failed: " + err.Error()), nil
		}
		s.track.fetch(conv, a.ID, early, arrived, time.Since(start))
		return toolResult(d), nil
	}
}

// toolResult returns the value both as JSON text, which every client reads,
// and as structured content, as MCP recommends.
func toolResult(v any) any {
	b, _ := json.Marshal(v)
	return map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": string(b)}},
		"structuredContent": v,
		"isError":           false,
	}
}

func toolError(msg string) any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": msg}},
		"isError": true,
	}
}
