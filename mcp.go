package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	mcpProtocol = "2025-11-25"
	// How long a server's list of tools counts before it is asked again.
	listFor = 5 * time.Minute
	// An answer from an MCP server larger than this is refused.
	maxMCPBody = 8 << 20
)

// mcpServer is a client of one MCP server, over Streamable HTTP.
type mcpServer struct {
	name   string
	cfg    serverConfig
	client *http.Client

	mu       sync.Mutex
	ready    bool
	session  string
	protocol string
	nextID   int
	tools    []mcpTool
	listed   time.Time
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func newMCPServer(name string, cfg serverConfig) *mcpServer {
	return &mcpServer{name: name, cfg: cfg, client: &http.Client{
		// A redirect could carry the token to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// list returns the allowed tools the server has now, and the allowed ones it
// does not have.
func (s *mcpServer) list(ctx context.Context) (found []mcpTool, missing []string, err error) {
	s.mu.Lock()
	if s.tools != nil && time.Since(s.listed) < listFor {
		defer s.mu.Unlock()
		return s.tools, nil, nil
	}
	s.mu.Unlock()

	byName := map[string]mcpTool{}
	cursor := ""
	for range 20 {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := s.request(ctx, "tools/list", params)
		if err != nil {
			return nil, nil, err
		}
		var page struct {
			Tools      []mcpTool `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, nil, fmt.Errorf("tools/list: %w", err)
		}
		for _, tool := range page.Tools {
			byName[tool.Name] = tool
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	found = []mcpTool{}
	for _, name := range s.cfg.Tools {
		if tool, ok := byName[name]; ok {
			found = append(found, tool)
		} else {
			missing = append(missing, name)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools, s.listed = found, time.Now()
	return found, missing, nil
}

// call runs a tool and returns what the model gets to read.
func (s *mcpServer) call(ctx context.Context, tool string, arguments json.RawMessage) (string, error) {
	raw, err := s.request(ctx, "tools/call", map[string]any{"name": tool, "arguments": arguments})
	if err != nil {
		return "", err
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("tools/call: %w", err)
	}
	var parts []string
	for _, content := range result.Content {
		if content.Type == "text" {
			parts = append(parts, content.Text)
		} else {
			parts = append(parts, "["+content.Type+" left out]")
		}
	}
	if len(parts) == 0 && len(result.Structured) > 0 {
		parts = append(parts, string(result.Structured))
	}
	text := strings.Join(parts, "\n")
	if result.IsError {
		text = "Error: " + text
	}
	return text, nil
}

// errSession says that the server has forgotten the session.
var errSession = errors.New("the server ended the session")

func (s *mcpServer) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		if err := s.initialize(ctx); err != nil {
			return nil, err
		}
		raw, err := s.send(ctx, method, params, true)
		if errors.Is(err, errSession) && attempt == 0 {
			s.mu.Lock()
			s.ready = false
			s.mu.Unlock()
			continue
		}
		return raw, err
	}
}

func (s *mcpServer) initialize(ctx context.Context) error {
	s.mu.Lock()
	ready := s.ready
	if !ready {
		s.session, s.protocol = "", ""
	}
	s.mu.Unlock()
	if ready {
		return nil
	}
	raw, err := s.send(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocol,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "mcp-chat-gateway", "version": version},
	}, true)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var result struct {
		Protocol string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	s.mu.Lock()
	s.protocol = result.Protocol
	s.mu.Unlock()
	if _, err := s.send(ctx, "notifications/initialized", nil, false); err != nil {
		return fmt.Errorf("initialized: %w", err)
	}
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	return nil
}

// send posts one message, and for a request waits for its answer, which
// comes as JSON or as an event stream.
func (s *mcpServer) send(ctx context.Context, method string, params any, wantsAnswer bool) (json.RawMessage, error) {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	s.mu.Lock()
	session, protocol := s.session, s.protocol
	id := 0
	if wantsAnswer {
		s.nextID++
		id = s.nextID
		message["id"] = id
	}
	s.mu.Unlock()

	body, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
	if s.cfg.TokenFile != "" {
		// Read each time, so a new token needs no restart.
		token, err := os.ReadFile(s.cfg.TokenFile)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && session != "" {
		return nil, errSession
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: %s", method, resp.Status)
	}
	if method == "initialize" {
		s.mu.Lock()
		s.session = resp.Header.Get("Mcp-Session-Id")
		s.mu.Unlock()
	}
	if !wantsAnswer {
		return nil, nil
	}
	limited := io.LimitReader(resp.Body, maxMCPBody)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		reader := bufio.NewReader(limited)
		for {
			data, err := nextEvent(reader)
			if err != nil {
				return nil, fmt.Errorf("%s: the stream ended without an answer: %w", method, err)
			}
			if raw, ok, err := rpcAnswer(data, id); ok || err != nil {
				return raw, err
			}
		}
	}
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	raw, ok, err := rpcAnswer(data, id)
	if err == nil && !ok {
		err = fmt.Errorf("%s: not an answer to this request", method)
	}
	return raw, err
}

// rpcAnswer returns the result in data if data answers the request id. A
// server may send other messages first, such as progress.
func rpcAnswer(data []byte, id int) (json.RawMessage, bool, error) {
	var answer struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return nil, false, err
	}
	if string(answer.ID) != fmt.Sprint(id) || (answer.Result == nil && answer.Error == nil) {
		return nil, false, nil
	}
	if answer.Error != nil {
		return nil, true, fmt.Errorf("%s (%d)", answer.Error.Message, answer.Error.Code)
	}
	return answer.Result, true, nil
}

// nextEvent reads the data of the next server-sent event.
func nextEvent(reader *bufio.Reader) ([]byte, error) {
	var data []byte
	has := false
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			// An event without its empty line is cut off: it does not count.
			return nil, err
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if has {
				return data, nil
			}
			continue
		}
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if has {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
			has = true
		}
	}
}
