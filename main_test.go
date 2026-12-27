package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeModel answers each request with the next of its scripted turns, and
// keeps what it was asked.
type fakeModel struct {
	*httptest.Server
	mu     sync.Mutex
	models string
	turns  []string
	asked  []map[string]any
}

func newFakeModel(t *testing.T, turns ...string) *fakeModel {
	m := &fakeModel{turns: turns, models: `{"data":[{"id":"m"}]}`}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, m.models)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.asked = append(m.asked, body)
		if len(m.turns) == 0 {
			http.Error(w, `{"error":"out of turns"}`, http.StatusInternalServerError)
			return
		}
		turn := m.turns[0]
		if len(m.turns) > 1 {
			m.turns = m.turns[1:]
		}
		if status, body, ok := strings.Cut(turn, "|"); ok && status == "400" {
			w.WriteHeader(400)
			fmt.Fprint(w, body)
			return
		}
		if body["stream"] != true {
			fmt.Fprint(w, turn)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, line := range strings.Split(strings.TrimSpace(turn), "\n") {
			fmt.Fprintf(w, "data: %s\n\n", line)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *fakeModel) request(i int) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked[i]
}

func (m *fakeModel) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.asked)
}

func text(content string) string {
	return fmt.Sprintf(`{"id":"T","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":null}}]}
{"id":"T","model":"m","choices":[{"index":0,"delta":{"content":%q}}]}
{"id":"T","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}
{"id":"T","model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}
[DONE]`, content)
}

// call streams calls of the tools named, with the arguments in two pieces.
func call(names ...string) string {
	lines := []string{`{"id":"C","model":"m","choices":[{"index":0,"delta":{"reasoning_content":"hm"}}]}`}
	for i, name := range names {
		lines = append(lines,
			fmt.Sprintf(`{"id":"C","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":"c%d","type":"function","function":{"name":%q,"arguments":"{\"a\""}}]}}]}`, i, i, name),
			fmt.Sprintf(`{"id":"C","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":":1}"}}]}}]}`, i))
	}
	return strings.Join(append(lines,
		`{"id":"C","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"C","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, `[DONE]`), "\n")
}

type fakeMCP struct {
	*httptest.Server
	mu       sync.Mutex
	calls    []string
	sessions int
	expire   bool
	sse      bool
	token    string
	result   string
	delay    time.Duration
}

func newFakeMCP(t *testing.T) *fakeMCP {
	m := &fakeMCP{result: `{"content":[{"type":"text","text":"all well"}]}`}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		var message struct {
			ID     *int
			Method string
			Params struct {
				Name      string
				Arguments json.RawMessage
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&message)
		if m.token != "" && r.Header.Get("Authorization") != "Bearer "+m.token {
			w.WriteHeader(401)
			return
		}
		session := fmt.Sprintf("s%d", m.sessions)
		if message.Method == "initialize" {
			m.sessions++
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("s%d", m.sessions))
		} else if r.Header.Get("Mcp-Session-Id") != session || m.expire {
			m.expire = false
			w.WriteHeader(404)
			return
		} else if r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
			w.WriteHeader(400)
			return
		}
		if message.ID == nil {
			w.WriteHeader(202)
			return
		}
		result := ""
		switch message.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{}}`
		case "tools/list":
			result = `{"tools":[{"name":"logs","description":"d","inputSchema":{"type":"object"}},{"name":"delete","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			time.Sleep(m.delay)
			m.calls = append(m.calls, message.Params.Name+string(message.Params.Arguments))
			result = m.result
		}
		answer := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, *message.ID, result)
		if m.sse {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, ": hello\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\ndata: %s\n\n", answer)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *fakeMCP) called() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func start(t *testing.T, model *fakeModel, mcp *fakeMCP, extra string) string {
	t.Helper()
	cfg, err := parseConfig(fmt.Appendf(nil, `{"upstream":"%s/v1/","servers":{"nexus":{"url":%q,"tools":["logs","gone"]}}%s}`, model.URL, mcp.URL, extra))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newGateway(cfg, slog.New(slog.DiscardHandler)).handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

const ownTool = `{"type":"function","function":{"name":"board_list","parameters":{"type":"object"}}}`

func ask(t *testing.T, url, fields string) (int, string) {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(
		`{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"hi"}]`+fields+`}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

type answer struct {
	text, finish string
	calls        []string
	ids          map[string]bool
	prompt       float64
	errors       int
}

func parse(t *testing.T, stream string) answer {
	t.Helper()
	a := answer{ids: map[string]bool{}}
	if !strings.HasSuffix(stream, "data: [DONE]\n\n") && !strings.Contains(stream, `"error"`) {
		t.Errorf("the stream has no end: %s", stream)
	}
	for _, event := range strings.Split(strings.TrimSpace(stream), "\n\n") {
		data := strings.TrimPrefix(event, "data: ")
		if data == "[DONE]" {
			continue
		}
		var chunk struct {
			ID      string
			Error   any
			Usage   map[string]any
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  delta
			}
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatal(err, data)
		}
		if chunk.Error != nil {
			a.errors++
			continue
		}
		a.ids[chunk.ID] = true
		if chunk.Usage != nil {
			a.prompt = chunk.Usage["prompt_tokens"].(float64)
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != nil {
				a.text += *choice.Delta.Content
			}
			for _, call := range choice.Delta.Calls {
				a.calls = append(a.calls, call.Function.Name+call.Function.Arguments)
			}
			a.finish += choice.Finish
		}
	}
	return a
}

func toolNames(request map[string]any) string {
	var names []string
	tools, _ := request["tools"].([]any)
	for _, tool := range tools {
		names = append(names, tool.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	return strings.Join(names, " ")
}

func TestRunsItsOwnTool(t *testing.T) {
	for _, sse := range []bool{false, true} {
		model, mcp := newFakeModel(t, call("nexus_logs"), text("Fine.")), newFakeMCP(t)
		mcp.sse = sse
		url := start(t, model, mcp, `,"instructions":"Use nexus_."`)
		_, body := ask(t, url, `,"stream":true,"top_k":7,"tools":[`+ownTool+`]`)
		got := parse(t, body)
		if got.text != "Fine." || got.finish != "stop" || len(got.calls) != 0 || len(got.ids) != 1 || got.prompt != 15 {
			t.Errorf("answer: %+v", got)
		}
		if strings.Contains(body, "nexus_logs") {
			t.Error("the application sees the gateway's call")
		}
		if calls := mcp.called(); len(calls) != 1 || calls[0] != `logs{"a":1}` {
			t.Errorf("calls: %v", calls)
		}
		first, second := model.request(0), model.request(1)
		// Only the allowed tool, beside the application's own.
		if names := toolNames(first); names != "board_list nexus_logs" {
			t.Errorf("tools: %s", names)
		}
		if first["top_k"] != 7.0 || first["parallel_tool_calls"] != false {
			t.Errorf("settings: %v", first)
		}
		messages := second["messages"].([]any)
		if len(messages) != 4 {
			t.Fatalf("messages: %v", messages)
		}
		if system := messages[0].(map[string]any)["content"]; system != "S\n\nUse nexus_." {
			t.Errorf("system message: %q", system)
		}
		if reasoning := messages[2].(map[string]any)["reasoning_content"]; reasoning != "hm" {
			t.Errorf("reasoning: %v", reasoning)
		}
		result := messages[3].(map[string]any)
		if result["content"] != "all well" || result["tool_call_id"] != "c0" || result["role"] != "tool" {
			t.Errorf("result: %v", result)
		}
	}
}

func TestLeavesTheApplicationsToolsAlone(t *testing.T) {
	model, mcp := newFakeModel(t, call("board_list")), newFakeMCP(t)
	_, body := ask(t, start(t, model, mcp, ""), `,"stream":true,"tools":[`+ownTool+`]`)
	got := parse(t, body)
	if got.finish != "tool_calls" || len(got.calls) != 1 || got.calls[0] != `board_list{"a":1}` {
		t.Errorf("answer: %+v", got)
	}
	if model.count() != 1 || len(mcp.called()) != 0 {
		t.Error("the gateway acted on the application's call")
	}
}

func TestLooksUpThenCallsTheApplicationsTool(t *testing.T) {
	model, mcp := newFakeModel(t, call("nexus_logs"), call("board_list")), newFakeMCP(t)
	_, body := ask(t, start(t, model, mcp, ""), `,"stream":true,"tools":[`+ownTool+`]`)
	if got := parse(t, body); got.finish != "tool_calls" || len(got.calls) != 1 || len(mcp.called()) != 1 {
		t.Errorf("answer: %+v", got)
	}
}

func TestMixedCallsOnlyReachTheApplication(t *testing.T) {
	model, mcp := newFakeModel(t, call("nexus_logs", "board_list")), newFakeMCP(t)
	_, body := ask(t, start(t, model, mcp, ""), `,"stream":true,"tools":[`+ownTool+`]`)
	got := parse(t, body)
	if len(got.calls) != 1 || !strings.HasPrefix(got.calls[0], "board_list") || len(mcp.called()) != 0 {
		t.Errorf("answer: %+v, calls %v", got, mcp.called())
	}
}

func TestWithoutStreaming(t *testing.T) {
	model := newFakeModel(t,
		`{"id":"1","choices":[{"message":{"content":"Let me look.","tool_calls":[{"id":"x","type":"function","function":{"name":"nexus_logs","arguments":""}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1}}`,
		`{"id":"2","choices":[{"message":{"content":"Fine."},"finish_reason":"stop"}],"usage":{"prompt_tokens":2}}`)
	mcp := newFakeMCP(t)
	status, body := ask(t, start(t, model, mcp, ""), "")
	if status != 200 || !strings.Contains(body, `"content":"Let me look.\n\nFine."`) || !strings.Contains(body, `"prompt_tokens":3`) {
		t.Errorf("%d %s", status, body)
	}
	if calls := mcp.called(); len(calls) != 1 || calls[0] != "logs{}" {
		t.Errorf("calls: %v", calls)
	}
}

func TestToolChoiceOfTheApplication(t *testing.T) {
	for _, choice := range []string{`"none"`, `"required"`, `{"type":"function","function":{"name":"board_list"}}`} {
		model, mcp := newFakeModel(t, text("ok")), newFakeMCP(t)
		ask(t, start(t, model, mcp, ""), `,"stream":true,"tools":[`+ownTool+`],"tool_choice":`+choice)
		if names := toolNames(model.request(0)); names != "board_list" {
			t.Errorf("%s: tools %s", choice, names)
		}
	}
}

func TestStopsAfterMaxRounds(t *testing.T) {
	// A model that never stops calling.
	model, mcp := newFakeModel(t, call("nexus_logs")), newFakeMCP(t)
	_, body := ask(t, start(t, model, mcp, `,"max_rounds":2`), `,"stream":true`)
	if got := parse(t, body); got.finish != "stop" || len(got.calls) != 0 {
		t.Errorf("answer: %+v", got)
	}
	if model.count() != 3 || model.request(2)["tool_choice"] != "none" || len(mcp.called()) != 2 {
		t.Errorf("asked %d times, %d calls", model.count(), len(mcp.called()))
	}
}

func TestToolFailuresReachTheModel(t *testing.T) {
	result := func(model *fakeModel) string {
		messages := model.request(1)["messages"].([]any)
		return messages[len(messages)-1].(map[string]any)["content"].(string)
	}
	t.Run("tool error", func(t *testing.T) {
		model, mcp := newFakeModel(t, call("nexus_logs"), text("ok")), newFakeMCP(t)
		mcp.result = `{"content":[{"type":"text","text":"no such container"}],"isError":true}`
		ask(t, start(t, model, mcp, ""), `,"stream":true`)
		if got := result(model); got != "Error: no such container" {
			t.Error(got)
		}
	})
	t.Run("too slow", func(t *testing.T) {
		model, mcp := newFakeModel(t, call("nexus_logs"), text("ok")), newFakeMCP(t)
		mcp.delay = 1500 * time.Millisecond
		ask(t, start(t, model, mcp, `,"tool_seconds":1`), `,"stream":true`)
		if got := result(model); !strings.HasPrefix(got, "Error: the tool did not answer") {
			t.Error(got)
		}
	})
	t.Run("too long", func(t *testing.T) {
		model, mcp := newFakeModel(t, call("nexus_logs"), text("ok")), newFakeMCP(t)
		mcp.result = `{"content":[{"type":"text","text":"ééééé"}]}`
		ask(t, start(t, model, mcp, `,"max_result_chars":2`), `,"stream":true`)
		if got := result(model); got != "éé\n[cut: the result was longer]" {
			t.Error(got)
		}
	})
	t.Run("broken arguments", func(t *testing.T) {
		broken := strings.ReplaceAll(call("nexus_logs"), `":1}"`, `":"`)
		model, mcp := newFakeModel(t, broken, text("ok")), newFakeMCP(t)
		ask(t, start(t, model, mcp, ""), `,"stream":true`)
		if got := result(model); !strings.Contains(got, "not a JSON object") || len(mcp.called()) != 0 {
			t.Error(got)
		}
	})
}

func TestSessionThatEnded(t *testing.T) {
	model, mcp := newFakeModel(t, call("nexus_logs"), text("Fine.")), newFakeMCP(t)
	url := start(t, model, mcp, "")
	ask(t, url, `,"stream":true`)
	mcp.mu.Lock()
	mcp.expire = true
	mcp.mu.Unlock()
	model.mu.Lock()
	model.turns = []string{call("nexus_logs"), text("Fine.")}
	model.mu.Unlock()
	ask(t, url, `,"stream":true`)
	if mcp.sessions != 2 || len(mcp.called()) != 2 {
		t.Errorf("%d sessions, calls %v", mcp.sessions, mcp.called())
	}
}

func TestWithoutItsToolServer(t *testing.T) {
	model, mcp := newFakeModel(t, text("Hello.")), newFakeMCP(t)
	mcp.Close()
	_, body := ask(t, start(t, model, mcp, ""), `,"stream":true`)
	if got := parse(t, body); got.text != "Hello." {
		t.Errorf("answer: %+v", got)
	}
	if model.request(0)["tools"] != nil {
		t.Error("tools without a server")
	}
}

func TestToolOfTheSameName(t *testing.T) {
	model, mcp := newFakeModel(t, text("x")), newFakeMCP(t)
	status, _ := ask(t, start(t, model, mcp, ""), `,"tools":[{"type":"function","function":{"name":"nexus_logs"}}]`)
	if status != 400 || model.count() != 0 {
		t.Errorf("status %d", status)
	}
}

func TestErrorsOfTheModel(t *testing.T) {
	t.Run("at once", func(t *testing.T) {
		model, mcp := newFakeModel(t, `400|{"error":"bad effort"}`), newFakeMCP(t)
		if status, body := ask(t, start(t, model, mcp, ""), `,"stream":true`); status != 400 || body != `{"error":"bad effort"}` {
			t.Errorf("%d %s", status, body)
		}
	})
	t.Run("in a later round", func(t *testing.T) {
		model, mcp := newFakeModel(t, call("nexus_logs"), `400|too long`), newFakeMCP(t)
		_, body := ask(t, start(t, model, mcp, ""), `,"stream":true`)
		if got := parse(t, body); got.errors != 1 || got.finish != "" {
			t.Errorf("%s", body)
		}
	})
	t.Run("broken off in a call", func(t *testing.T) {
		cut := strings.Split(call("nexus_logs"), "\n")[:2]
		model, mcp := newFakeModel(t, strings.Join(cut, "\n")), newFakeMCP(t)
		_, body := ask(t, start(t, model, mcp, ""), `,"stream":true`)
		if got := parse(t, body); got.errors != 1 || len(mcp.called()) != 0 {
			t.Errorf("%s, calls %v", body, mcp.called())
		}
	})
	t.Run("down", func(t *testing.T) {
		model, mcp := newFakeModel(t), newFakeMCP(t)
		model.Close()
		if status, _ := ask(t, start(t, model, mcp, ""), ""); status != 502 {
			t.Errorf("status %d", status)
		}
	})
}

func TestBadRequests(t *testing.T) {
	model, mcp := newFakeModel(t, text("x")), newFakeMCP(t)
	url := start(t, model, mcp, "")
	for _, body := range []string{"", "[]", "{}", `{"messages":[]}`, `{"messages":[{}],"stream":"yes"}`} {
		resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("%q: %d", body, resp.StatusCode)
		}
	}
	resp, err := http.Get(url + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); string(body) != `{"data":[{"id":"m"}]}` {
		t.Errorf("models: %s", body)
	}
}

func TestOnlyTheModelsAllowed(t *testing.T) {
	model := newFakeModel(t, text("x"))
	model.models = `{"object":"list","data":[{"id":"secret"},{"id":"m","size":7},{"id":"big"}]}`
	cfg, err := parseConfig([]byte(`{"upstream":"` + model.URL + `/v1","models":["big","gone","m"],"request":{"extra":{"a":false}}}`))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newGateway(cfg, slog.New(slog.DiscardHandler)).handler())
	defer server.Close()
	list := func() (int, string) {
		resp, err := http.Get(server.URL + "/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if status, body := list(); status != 200 || body != `{"data":[{"id":"big"},{"id":"m","size":7}],"object":"list"}` {
		t.Errorf("%d %s", status, body)
	}
	model.models = `{"data":[]}`
	if status, body := list(); status != 200 || body != `{"data":[]}` {
		t.Errorf("none of them: %d %s", status, body)
	}
	model.models = `<html>`
	if status, _ := list(); status != 502 {
		t.Errorf("not a list: %d", status)
	}
	for body, want := range map[string]int{
		`"model":"m"`:                  200,
		`"model":"m","extra":"theirs"`: 200,
		`"model":"secret"`:             403,
		`"model":"m:suffix=1"`:         403,
		`"model":"M"`:                  403,
		`"model":["m"]`:                403,
		`"model":"m","model":"secret"`: 403,
		`"stream":false`:               403,
	} {
		resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"stream":true,`+body+`}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, not %d", body, resp.StatusCode, want)
		}
	}
	if model.count() != 2 {
		t.Fatalf("the model was asked %d times", model.count())
	}
	for i := range 2 {
		if got := fmt.Sprint(model.request(i)["extra"]); got != "map[a:false]" {
			t.Errorf("extra: %s", got)
		}
	}
}

func TestInstructWithoutSystemMessage(t *testing.T) {
	got := instruct([]json.RawMessage{json.RawMessage(`{"role":"user","content":"hi"}`)}, "T")
	if len(got) != 2 || !strings.Contains(string(got[0]), `"system"`) {
		t.Errorf("%s", got)
	}
	got = instruct([]json.RawMessage{json.RawMessage(`{"role":"system","content":[{"type":"text","text":"S"}]}`)}, "T")
	if len(got) != 1 || !strings.Contains(string(got[0]), `"text":"T"`) {
		t.Errorf("%s", got)
	}
}

func TestToken(t *testing.T) {
	mcp := newFakeMCP(t)
	mcp.token = "secret"
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := newMCPServer("x", serverConfig{URL: mcp.URL, Tools: []string{"logs"}, TokenFile: file})
	if found, _, err := server.list(context.Background()); err != nil || len(found) != 1 {
		t.Error(found, err)
	}
}

func TestConfig(t *testing.T) {
	good := `{"upstream":"http://m/v1","servers":{"a":{"url":"http://a/mcp","tools":["t"]}}}`
	if _, err := parseConfig([]byte(good)); err != nil {
		t.Error(err)
	}
	for name, bad := range map[string]string{
		"no models":        `{"upstream":"http://m","models":[]}`,
		"empty model":      `{"upstream":"http://m","models":[""]}`,
		"app's field":      `{"upstream":"http://m","request":{"model":"x"}}`,
		"unknown setting":  `{"upstream":"http://m","extra":1}`,
		"no upstream":      `{}`,
		"no tools":         `{"upstream":"http://m","servers":{"a":{"url":"http://a"}}}`,
		"server's name":    `{"upstream":"http://m","servers":{"a_b":{"url":"http://a","tools":["t"]}}}`,
		"tool's name":      `{"upstream":"http://m","servers":{"a":{"url":"http://a","tools":["*"]}}}`,
		"address":          `{"upstream":"http://u:p@m"}`,
		"rounds":           `{"upstream":"http://m","max_rounds":0}`,
		"more after it":    good + `{}`,
		"listen, no port":  `{"upstream":"http://m","listen":"x"}`,
		"scheme of server": `{"upstream":"http://m","servers":{"a":{"url":"ftp://a","tools":["t"]}}}`,
	} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCommandLine(t *testing.T) {
	var out, errs bytes.Buffer
	if code := run([]string{"--version"}, nil, &out, &errs); code != 0 || out.String() != "mcp-chat-gateway "+version+"\n" {
		t.Error(code, out.String())
	}
	if code := run([]string{"--help"}, nil, &out, &errs); code != 2 {
		t.Error(code)
	}
	if code := run(nil, nil, &out, &errs); code != 2 {
		t.Error("started without a configuration")
	}
}
