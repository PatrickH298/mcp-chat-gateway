package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// A chat can hold pictures, so this is generous.
const maxRequest = 64 << 20

type gateway struct {
	cfg      config
	log      *slog.Logger
	upstream *http.Client
	servers  []*mcpServer
}

func newGateway(cfg config, log *slog.Logger) *gateway {
	g := &gateway{cfg: cfg, log: log, upstream: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for name, server := range cfg.Servers {
		g.servers = append(g.servers, newMCPServer(name, server))
	}
	// The model reads its tools first: in another order, it would have to read
	// the whole chat again.
	slices.SortFunc(g.servers, func(a, b *mcpServer) int { return strings.Compare(a.name, b.name) })
	return g
}

func (g *gateway) handler() http.Handler {
	mux := http.NewServeMux()
	// Healthy without the model or the tools: restarting this would not bring
	// them back.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /v1/models", g.models)
	mux.HandleFunc("POST /v1/chat/completions", g.chat)
	return mux
}

// ask sends a request on to the model's server.
func (g *gateway) ask(ctx context.Context, method, path string, from http.Header, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.cfg.Upstream+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"Authorization", "Accept"} {
		if value := from.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return g.upstream.Do(req)
}

func (g *gateway) models(w http.ResponseWriter, r *http.Request) {
	resp, err := g.ask(r.Context(), http.MethodGet, "/models", r.Header, nil)
	if err != nil {
		g.log.Error("the model's server did not answer", "error", err)
		writeError(w, http.StatusBadGateway, "The model's server did not answer.")
		return
	}
	if g.cfg.Models == nil || resp.StatusCode != http.StatusOK {
		relay(w, resp)
		return
	}
	defer resp.Body.Close()
	var list map[string]json.RawMessage
	var found []json.RawMessage
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRequest))
	if err == nil {
		err = json.Unmarshal(body, &list)
	}
	if err == nil {
		err = optional(list["data"], &found)
	}
	if err != nil {
		g.log.Error("not a list of models", "error", err)
		writeError(w, http.StatusBadGateway, "The model's server did not answer with a list of models.")
		return
	}
	// In the order of the configuration, with what the server says of each.
	allowed := []json.RawMessage{}
	for _, name := range g.cfg.Models {
		at := slices.IndexFunc(found, func(raw json.RawMessage) bool {
			var model struct {
				ID string `json:"id"`
			}
			return json.Unmarshal(raw, &model) == nil && model.ID == name
		})
		if at < 0 {
			g.log.Warn("the model's server does not have this model", "model", name)
			continue
		}
		allowed = append(allowed, found[at])
	}
	list["data"] = mustMarshal(allowed)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(mustMarshal(list))
}

// relay passes an answer on as it is.
func relay(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	for _, name := range []string{"Content-Type", "Retry-After"} {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func errorBody(message string) []byte {
	data, _ := json.Marshal(map[string]any{"error": map[string]string{"message": message, "type": "gateway_error"}})
	return data
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(errorBody(message))
}

// target is where a tool that the gateway added runs.
type target struct {
	server *mcpServer
	tool   string
}

// tools collects what the servers offer now. A server that does not answer
// only takes its own tools away.
func (g *gateway) tools(ctx context.Context) ([]json.RawMessage, map[string]target) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lists := make([][]mcpTool, len(g.servers))
	var wait sync.WaitGroup
	for i, server := range g.servers {
		wait.Go(func() {
			found, missing, err := server.list(ctx)
			if err != nil {
				g.log.Warn("no tools from this server", "server", server.name, "error", err)
			}
			if len(missing) > 0 {
				g.log.Warn("the server does not have these tools", "server", server.name, "tools", missing)
			}
			lists[i] = found
		})
	}
	wait.Wait()

	var definitions []json.RawMessage
	targets := map[string]target{}
	for i, server := range g.servers {
		for _, tool := range lists[i] {
			name := server.name + "_" + tool.Name
			parameters := tool.InputSchema
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			definition, err := json.Marshal(map[string]any{"type": "function", "function": map[string]any{
				"name": name, "description": tool.Description, "parameters": parameters,
			}})
			if err != nil {
				g.log.Warn("the tool's definition is not valid", "tool", name, "error", err)
				continue
			}
			definitions = append(definitions, definition)
			targets[name] = target{server, tool.Name}
		}
	}
	return definitions, targets
}

// chat answers one request of the application: it asks the model, runs the
// tools of its own that the model calls, and asks again with their results,
// until the model answers or calls a tool of the application's.
func (g *gateway) chat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "The request is too large or was cut off.")
		return
	}
	// Raw, so that settings this program does not know reach the model.
	var request map[string]json.RawMessage
	var messages, clientTools []json.RawMessage
	var stream bool
	if err = json.Unmarshal(body, &request); err == nil {
		err = errors.Join(optional(request["messages"], &messages), optional(request["tools"], &clientTools),
			optional(request["stream"], &stream))
	}
	if err != nil || len(messages) == 0 {
		writeError(w, http.StatusBadRequest, "Not a chat completions request.")
		return
	}

	if g.cfg.Models != nil {
		var model string
		if json.Unmarshal(request["model"], &model) != nil || !slices.Contains(g.cfg.Models, model) {
			writeError(w, http.StatusForbidden, "This model is not among those allowed here: "+strings.Join(g.cfg.Models, ", ")+".")
			return
		}
	}

	// With another tool_choice, the application wants one of its own tools
	// called, or none.
	var choice string
	added, targets := []json.RawMessage(nil), map[string]target{}
	if raw := request["tool_choice"]; raw == nil || (json.Unmarshal(raw, &choice) == nil && (choice == "auto" || choice == "")) {
		added, targets = g.tools(r.Context())
	}
	for _, raw := range clientTools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(raw, &tool)
		if _, taken := targets[tool.Function.Name]; taken {
			// Two tools of one name: whose call it is could not be told.
			writeError(w, http.StatusBadRequest, "The tool "+tool.Function.Name+" has the name of one of the gateway's.")
			return
		}
	}
	if len(targets) > 0 {
		request["tools"] = mustMarshal(append(slices.Clone(clientTools), added...))
		// One call at a time, so that a turn does not mix the two kinds.
		request["parallel_tool_calls"] = json.RawMessage("false")
		if g.cfg.Instructions != "" {
			messages = instruct(messages, g.cfg.Instructions)
		}
	}

	maps.Copy(request, g.cfg.Request)

	out := &answerWriter{w: w, stream: stream}
	started := time.Now()
	budget := time.Duration(g.cfg.BudgetSecs) * time.Second
	for round := 1; ; round++ {
		if len(targets) > 0 && (round > g.cfg.MaxRounds || time.Since(started) > budget) {
			// Enough looked up: now it has to answer.
			request["tool_choice"] = json.RawMessage(`"none"`)
		}
		request["messages"] = mustMarshal(messages)
		resp, err := g.ask(r.Context(), http.MethodPost, "/chat/completions", r.Header, mustMarshal(request))
		if err != nil {
			if r.Context().Err() == nil {
				g.log.Error("the model's server did not answer", "error", err)
				out.fail(http.StatusBadGateway, "The model's server did not answer.")
			}
			return
		}
		if resp.StatusCode != http.StatusOK {
			if !out.started {
				relay(w, resp)
				return
			}
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			g.log.Error("the model's server refused a later round", "status", resp.Status)
			out.fail(http.StatusBadGateway, "The model's server answered "+resp.Status+": "+string(detail))
			return
		}

		turn, err := out.read(resp)
		resp.Body.Close()
		if err != nil {
			if r.Context().Err() == nil {
				g.log.Error("the model's answer broke off", "error", err)
				out.fail(http.StatusBadGateway, "The model's answer broke off.")
			}
			return
		}
		mine := 0
		for _, call := range turn.calls {
			if _, ok := targets[call.Function.Name]; ok {
				mine++
			}
		}
		// Calls count only once the model has finished them, and not after it
		// was told to call nothing.
		if mine == 0 || turn.finish == "length" || string(request["tool_choice"]) == `"none"` {
			out.finish(turn, targets)
			return
		}
		if mine < len(turn.calls) {
			// Despite parallel_tool_calls. The application cannot be told of the
			// gateway's calls, so it gets its own, and the model can ask again.
			g.log.Info("left out the gateway's calls beside the application's", "calls", mine)
			out.finish(turn, targets)
			return
		}
		messages = append(messages, turn.message())
		for _, call := range turn.calls {
			result := g.run(r.Context(), targets[call.Function.Name], call)
			if r.Context().Err() != nil {
				return
			}
			messages = append(messages, mustMarshal(map[string]string{
				"role": "tool", "tool_call_id": call.ID, "content": result,
			}))
		}
	}
}

// run calls a tool. The model gets a failure as text, so it can try something
// else or say so.
func (g *gateway) run(ctx context.Context, to target, call *toolCall) string {
	arguments := json.RawMessage(call.Function.Arguments)
	if strings.TrimSpace(call.Function.Arguments) == "" {
		arguments = json.RawMessage("{}")
	}
	var object map[string]any
	if json.Unmarshal(arguments, &object) != nil || object == nil {
		return "Error: the arguments are not a JSON object."
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(g.cfg.ToolSeconds)*time.Second)
	defer cancel()
	started := time.Now()
	text, err := to.server.call(ctx, to.tool, arguments)
	// Not the arguments or the result: they can hold what the chat is about.
	log := g.log.With("tool", call.Function.Name, "took", time.Since(started).Round(time.Millisecond))
	if err != nil {
		log.Warn("tool failed", "error", err)
		return "Error: the tool did not answer: " + err.Error()
	}
	log.Info("tool ran", "chars", len(text))
	if runes := []rune(text); len(runes) > g.cfg.MaxResult {
		text = string(runes[:g.cfg.MaxResult]) + "\n[cut: the result was longer]"
	}
	return text
}

func optional(raw json.RawMessage, into any) error {
	if raw == nil {
		return nil
	}
	return json.Unmarshal(raw, into)
}

func mustMarshal(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		// Only strings, and JSON that was parsed before.
		panic(err)
	}
	return data
}

// instruct adds text to the system message, as some models take only one, and
// only at the start.
func instruct(messages []json.RawMessage, text string) []json.RawMessage {
	var first map[string]json.RawMessage
	if json.Unmarshal(messages[0], &first) == nil {
		var role, content string
		_ = json.Unmarshal(first["role"], &role)
		if role == "system" || role == "developer" {
			var parts []json.RawMessage
			switch {
			case json.Unmarshal(first["content"], &content) == nil:
				first["content"] = mustMarshal(content + "\n\n" + text)
			case json.Unmarshal(first["content"], &parts) == nil:
				first["content"] = mustMarshal(append(parts, mustMarshal(map[string]string{"type": "text", "text": text})))
			}
			return append([]json.RawMessage{mustMarshal(first)}, messages[1:]...)
		}
	}
	return append([]json.RawMessage{mustMarshal(map[string]string{"role": "system", "content": text})}, messages...)
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// turn is one answer of the model.
type turn struct {
	content   strings.Builder
	reasoning strings.Builder
	calls     []*toolCall
	finish    string
	// The last chunk's own fields, or the whole answer when not streamed.
	envelope map[string]json.RawMessage
}

// message is the turn as the model gets it back, with its reasoning: models
// that think between tool calls expect to find it.
func (t *turn) message() json.RawMessage {
	message := map[string]any{"role": "assistant", "content": t.content.String(), "tool_calls": t.calls}
	if t.reasoning.Len() > 0 {
		message["reasoning_content"] = t.reasoning.String()
	}
	return mustMarshal(message)
}

// answerWriter makes one answer to the application out of all turns.
type answerWriter struct {
	w       http.ResponseWriter
	stream  bool
	started bool
	id      json.RawMessage
	usage   map[string]any
	// The text so far, of all turns.
	content, reasoning strings.Builder
}

// text adds a piece to a turn's text and to that of all, and returns it as it
// goes out: what a model says after a tool starts a new paragraph.
func (a *answerWriter) text(all, turn *strings.Builder, piece string) string {
	if turn.Len() == 0 && all.Len() > 0 {
		turn.WriteString(piece)
		piece = "\n\n" + piece
	} else {
		turn.WriteString(piece)
	}
	all.WriteString(piece)
	return piece
}

type delta struct {
	Content   *string `json:"content"`
	Reasoning *string `json:"reasoning_content"`
	Calls     []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (a *answerWriter) read(resp *http.Response) (*turn, error) {
	if a.stream {
		return a.readStream(resp.Body)
	}
	t := &turn{}
	if err := json.NewDecoder(resp.Body).Decode(&t.envelope); err != nil {
		return nil, err
	}
	var choices []struct {
		Finish  string `json:"finish_reason"`
		Message struct {
			Content   *string     `json:"content"`
			Reasoning *string     `json:"reasoning_content"`
			Calls     []*toolCall `json:"tool_calls"`
		} `json:"message"`
	}
	if err := json.Unmarshal(t.envelope["choices"], &choices); err != nil || len(choices) == 0 {
		return nil, errors.New("an answer without a choice")
	}
	first := choices[0]
	if text := first.Message.Content; text != nil && *text != "" {
		a.text(&a.content, &t.content, *text)
	}
	if text := first.Message.Reasoning; text != nil && *text != "" {
		a.text(&a.reasoning, &t.reasoning, *text)
	}
	t.calls, t.finish = first.Message.Calls, first.Finish
	a.count(t.envelope["usage"])
	return t, nil
}

// readStream passes text on as it comes. Tool calls and the end wait for
// finish: whose calls they are shows only once they are complete.
func (a *answerWriter) readStream(body io.Reader) (*turn, error) {
	t := &turn{envelope: map[string]json.RawMessage{}}
	reader := bufio.NewReader(body)
	for {
		data, err := nextEvent(reader)
		if err != nil {
			if errors.Is(err, io.EOF) && t.finish != "" {
				return t, nil
			}
			return nil, err
		}
		if string(data) == "[DONE]" {
			if t.finish == "" {
				return nil, errors.New("the stream ended without a finish reason")
			}
			return t, nil
		}
		var chunk map[string]json.RawMessage
		if err := json.Unmarshal(data, &chunk); err != nil {
			return nil, err
		}
		if chunk["error"] != nil {
			return nil, fmt.Errorf("the model's server: %s", chunk["error"])
		}
		if a.id == nil {
			a.id = chunk["id"]
		}
		a.count(chunk["usage"])
		delete(chunk, "usage")
		var choices []struct {
			Finish *string `json:"finish_reason"`
			Delta  delta   `json:"delta"`
		}
		if err := optional(chunk["choices"], &choices); err != nil {
			return nil, err
		}
		delete(chunk, "choices")
		for key, value := range chunk {
			t.envelope[key] = value
		}
		if len(choices) == 0 {
			continue
		}
		choice := choices[0]
		out := map[string]string{}
		if text := choice.Delta.Content; text != nil && *text != "" {
			out["content"] = a.text(&a.content, &t.content, *text)
		}
		if text := choice.Delta.Reasoning; text != nil && *text != "" {
			out["reasoning_content"] = a.text(&a.reasoning, &t.reasoning, *text)
		}
		if len(out) > 0 {
			a.chunk(chunk, out, nil)
		}
		for _, part := range choice.Delta.Calls {
			if part.Index < 0 || part.Index > len(t.calls) {
				return nil, errors.New("a tool call out of order")
			}
			if part.Index == len(t.calls) {
				t.calls = append(t.calls, &toolCall{Type: "function"})
			}
			call := t.calls[part.Index]
			if part.ID != "" {
				call.ID = part.ID
			}
			call.Function.Name += part.Function.Name
			call.Function.Arguments += part.Function.Arguments
		}
		if choice.Finish != nil {
			t.finish = *choice.Finish
		}
	}
}

// count adds up what all turns used.
func (a *answerWriter) count(raw json.RawMessage) {
	var usage map[string]any
	if raw == nil || json.Unmarshal(raw, &usage) != nil || usage == nil {
		return
	}
	a.usage, _ = add(a.usage, usage).(map[string]any)
}

func add(a, b any) any {
	switch b := b.(type) {
	case float64:
		if a, ok := a.(float64); ok {
			return a + b
		}
	case map[string]any:
		sum := map[string]any{}
		if a, ok := a.(map[string]any); ok {
			for key, value := range a {
				sum[key] = value
			}
		}
		for key, value := range b {
			sum[key] = add(sum[key], value)
		}
		return sum
	}
	return b
}

func (a *answerWriter) send(data []byte) {
	if !a.started {
		a.w.Header().Set("Content-Type", "text/event-stream")
		a.w.Header().Set("Cache-Control", "no-cache")
		a.w.WriteHeader(http.StatusOK)
		a.started = true
	}
	// A failure to write means the application hung up, which ends the
	// request's context.
	_, _ = fmt.Fprintf(a.w, "data: %s\n\n", data)
	_ = http.NewResponseController(a.w).Flush()
}

func (a *answerWriter) chunk(envelope map[string]json.RawMessage, delta, finish any) {
	chunk := map[string]any{}
	for key, value := range envelope {
		chunk[key] = value
	}
	if a.id != nil {
		// One answer has one id, whatever number of turns it took.
		chunk["id"] = a.id
	}
	chunk["object"] = "chat.completion.chunk"
	chunk["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
	a.send(mustMarshal(chunk))
}

// finish ends the answer with the last turn, and with the calls in it that are
// the application's to run.
func (a *answerWriter) finish(t *turn, targets map[string]target) {
	calls := []*toolCall{}
	for _, call := range t.calls {
		if _, ok := targets[call.Function.Name]; !ok {
			calls = append(calls, call)
		}
	}
	reason := t.finish
	if len(calls) == 0 && reason == "tool_calls" {
		reason = "stop"
	}
	if a.stream {
		for i, call := range calls {
			a.chunk(t.envelope, map[string]any{"tool_calls": []any{map[string]any{
				"index": i, "id": call.ID, "type": "function", "function": call.Function,
			}}}, nil)
		}
		a.chunk(t.envelope, map[string]any{}, reason)
		if a.usage != nil {
			usage := map[string]any{"object": "chat.completion.chunk", "choices": []any{}, "usage": a.usage}
			for _, key := range []string{"created", "model"} {
				if value := t.envelope[key]; value != nil {
					usage[key] = value
				}
			}
			usage["id"] = a.id
			a.send(mustMarshal(usage))
		}
		a.send([]byte("[DONE]"))
		return
	}
	message := map[string]any{"role": "assistant", "content": a.content.String()}
	if a.reasoning.Len() > 0 {
		message["reasoning_content"] = a.reasoning.String()
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
	}
	t.envelope["choices"] = mustMarshal([]any{map[string]any{"index": 0, "message": message, "finish_reason": reason}})
	if a.usage != nil {
		t.envelope["usage"] = mustMarshal(a.usage)
	}
	a.w.Header().Set("Content-Type", "application/json")
	_, _ = a.w.Write(mustMarshal(t.envelope))
}

func (a *answerWriter) fail(status int, message string) {
	if a.started {
		a.send(errorBody(message))
		return
	}
	writeError(a.w, status, message)
}
