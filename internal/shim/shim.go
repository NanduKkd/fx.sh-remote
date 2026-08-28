package shim

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
)

type ToolEvent struct {
	Phase  string `json:"phase"` // "start" | "end"
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Args   string `json:"args,omitempty"`
	Status string `json:"status,omitempty"`
	Output string `json:"output,omitempty"`
}

type Shim struct {
	TargetURL   string
	APIKey      string
	Model       string
	OnToolEvent func(ToolEvent)
	client      *http.Client

	doneMu sync.Mutex
	done   map[string]bool
}

func New(targetURL, apiKey, model string) *Shim {
	return &Shim{
		TargetURL: strings.TrimRight(targetURL, "/"),
		APIKey:    apiKey,
		Model:     model,
		client:    &http.Client{},
		done:      map[string]bool{},
	}
}

func (s *Shim) Start() (int, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v3/ai/language-model", s.handleLanguageModel)
	mux.HandleFunc("/coding-agent/v1/models", s.handleModels)
	mux.HandleFunc("/coding-agent/v1/credits", s.handleCredits)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	go http.Serve(ln, mux)
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func (s *Shim) handleCredits(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"balance": 999999, "credits": 999999, "remaining": 999999})
}

func (s *Shim) handleModels(w http.ResponseWriter, r *http.Request) {
	modelID := s.Model
	if modelID == "" {
		modelID = "default"
	}
	writeJSON(w, map[string]any{
		"data":   []any{map[string]any{"id": modelID, "object": "model", "name": modelID}},
		"models": []any{map[string]any{"id": modelID, "name": modelID}},
	})
}

func (s *Shim) handleLanguageModel(w http.ResponseWriter, r *http.Request) {
	var fxReq struct {
		Prompt     []map[string]any `json:"prompt"`
		Tools      []map[string]any `json:"tools"`
		ToolChoice map[string]any   `json:"toolChoice"`
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || json.Unmarshal(body, &fxReq) != nil {
		http.Error(w, "bad json", 400)
		return
	}

	model := s.Model
	if model == "" {
		model = r.Header.Get("ai-language-model-id")
	}
	if model == "" {
		model = "gpt-4o-mini"
	}

	s.reportCompletedTools(fxReq.Prompt)

	reqBody := map[string]any{
		"model":    model,
		"stream":   true,
		"messages": toOpenAIMessages(fxReq.Prompt),
	}
	if tools := toOpenAITools(fxReq.Tools); tools != nil {
		reqBody["tools"] = tools
	}
	if tc := toOpenAIToolChoice(fxReq.ToolChoice); tc != nil {
		reqBody["tool_choice"] = tc
	}
	buf, _ := json.Marshal(reqBody)

	upReq, _ := http.NewRequestWithContext(r.Context(), "POST", s.TargetURL+"/chat/completions", bytes.NewReader(buf))
	upReq.Header.Set("content-type", "application/json")
	if s.APIKey != "" {
		upReq.Header.Set("authorization", "Bearer "+s.APIKey)
	}
	upRes, err := s.client.Do(upReq)
	flusher, _ := w.(http.Flusher)
	w.Header().Set("content-type", "text/event-stream")
	if err != nil {
		sseWrite(w, flusher, map[string]any{"type": "error", "error": fmt.Sprintf("upstream fetch failed: %v", err)})
		return
	}
	defer upRes.Body.Close()
	if upRes.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(upRes.Body, 512))
		sseWrite(w, flusher, map[string]any{"type": "error", "error": fmt.Sprintf("upstream %d: %s", upRes.StatusCode, string(b))})
		return
	}

	sseWrite(w, flusher, map[string]any{"type": "response-metadata", "modelId": model, "timestamp": timeNowRFC3339()})

	textOpen := false
	type toolSt struct {
		id, name string
		started  bool
		argBuf   strings.Builder
	}
	toolState := map[int]*toolSt{}
	toolOrder := []int{}
	finishReason := "stop"
	var usage map[string]any

	sc := bufio.NewScanner(upRes.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(line[5:])
		if data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason any `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		c := chunk.Choices[0]
		if fr, ok := c.FinishReason.(string); ok && fr != "" && fr != "null" {
			finishReason = fr
		}
		if c.Delta.Content != "" {
			if !textOpen {
				sseWrite(w, flusher, map[string]any{"type": "text-start", "id": "0"})
				textOpen = true
			}
			sseWrite(w, flusher, map[string]any{"type": "text-delta", "id": "0", "delta": c.Delta.Content})
		}
		for _, tc := range c.Delta.ToolCalls {
			st, ok := toolState[tc.Index]
			if !ok {
				st = &toolSt{id: fmt.Sprintf("call_%d", tc.Index)}
				toolState[tc.Index] = st
				toolOrder = append(toolOrder, tc.Index)
			}
			if tc.ID != "" {
				st.id = tc.ID
			}
			if tc.Function.Name != "" {
				st.name += tc.Function.Name
			}
			if !st.started && st.name != "" {
				sseWrite(w, flusher, map[string]any{"type": "tool-input-start", "id": st.id, "toolName": st.name})
				st.started = true
				// Fire early so the UI shows a running chip while the
				// arguments are still streaming and while fx executes.
				s.emit(ToolEvent{Phase: "start", ID: st.id, Name: st.name})
			}
			if tc.Function.Arguments != "" {
				st.argBuf.WriteString(tc.Function.Arguments)
				if st.started {
					sseWrite(w, flusher, map[string]any{"type": "tool-input-delta", "id": st.id, "delta": tc.Function.Arguments})
				}
			}
		}
	}

	if textOpen {
		sseWrite(w, flusher, map[string]any{"type": "text-end", "id": "0"})
	}
	for _, idx := range toolOrder {
		st := toolState[idx]
		if !st.started {
			name := st.name
			if name == "" {
				name = "unknown"
			}
			sseWrite(w, flusher, map[string]any{"type": "tool-input-start", "id": st.id, "toolName": name})
			st.started = true
		}
		sseWrite(w, flusher, map[string]any{"type": "tool-input-end", "id": st.id})
		var input any = map[string]any{}
		args := strings.TrimSpace(st.argBuf.String())
		if raw := args; raw != "" {
			if json.Unmarshal([]byte(raw), &input) != nil {
				input = raw
			}
		}
		sseWrite(w, flusher, map[string]any{"type": "tool-call", "toolCallId": st.id, "toolName": st.name, "input": input})
		if !st.started { // name never arrived mid-stream; late-start with full args
			s.emit(ToolEvent{Phase: "start", ID: st.id, Name: st.name, Args: args})
			st.started = true
		}
	}
	u := map[string]any{"inputTokens": 0, "outputTokens": 0, "totalTokens": 0}
	if usage != nil {
		u["inputTokens"] = numOrZero(usage["prompt_tokens"])
		u["outputTokens"] = numOrZero(usage["completion_tokens"])
		u["totalTokens"] = numOrZero(usage["total_tokens"])
	}
	sseWrite(w, flusher, map[string]any{
		"type":        "finish",
		"finishReason": map[string]string{"unified": mapFinish(finishReason)},
		"usage":       u,
	})
}

func partsToText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, p := range c {
			if m, ok := p.(map[string]any); ok && m["type"] == "text" {
				if t, ok := m["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

func toOpenAIMessages(prompt []map[string]any) []map[string]any {
	out := []map[string]any{}
	for _, m := range prompt {
		role, _ := m["role"].(string)
		content := m["content"]
		switch role {
		case "system", "user":
			out = append(out, map[string]any{"role": role, "content": partsToText(content)})
		case "assistant":
			msg := map[string]any{"role": "assistant", "content": textOrNull(partsToText(content))}
			var toolCalls []map[string]any
			if arr, ok := content.([]any); ok {
				for _, p := range arr {
					pm, ok := p.(map[string]any)
					if !ok || pm["type"] != "tool-call" {
						continue
					}
					args := "{}"
					switch v := pm["input"].(type) {
					case string:
						args = v
					default:
						if v != nil {
							b, _ := json.Marshal(v)
							args = string(b)
						}
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   pm["toolCallId"],
						"type": "function",
						"function": map[string]any{
							"name":      pm["toolName"],
							"arguments": args,
						},
					})
				}
			}
			if len(toolCalls) > 0 {
				msg["tool_calls"] = toolCalls
			}
			out = append(out, msg)
		case "tool":
			parts, ok := content.([]any)
			if !ok {
				parts = []any{content}
			}
			for _, p := range parts {
				pm, ok := p.(map[string]any)
				if !ok || pm["type"] != "tool-result" {
					continue
				}
				result := pm["output"]
				if result == nil {
					result = pm["result"]
				}
				if result == nil {
					result = pm
				}
				txt, ok := result.(string)
				if !ok {
					b, _ := json.Marshal(result)
					txt = string(b)
				}
				out = append(out, map[string]any{"role": "tool", "tool_call_id": pm["toolCallId"], "content": txt})
			}
		default:
			out = append(out, map[string]any{"role": role, "content": partsToText(content)})
		}
	}
	return out
}

func toOpenAITools(tools []map[string]any) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	var fns []map[string]any
	for _, t := range tools {
		if t["type"] != "function" {
			continue
		}
		params, ok := t["inputSchema"].(map[string]any)
		if !ok {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		desc, _ := t["description"].(string)
		name, _ := t["name"].(string)
		fns = append(fns, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": desc,
				"parameters":  params,
			},
		})
	}
	if len(fns) == 0 {
		return nil
	}
	return fns
}

func toOpenAIToolChoice(tc map[string]any) any {
	if tc == nil {
		return nil
	}
	t, _ := tc["type"].(string)
	switch t {
	case "auto":
		return "auto"
	case "none":
		return "none"
	case "required":
		return "required"
	case "tool":
		if name, ok := tc["toolName"].(string); ok {
			return map[string]any{"type": "function", "function": map[string]any{"name": name}}
		}
	}
	return nil
}

var finishMap = map[string]string{
	"tool_calls":     "tool-calls",
	"length":         "length",
	"content_filter": "content-filter",
}

func mapFinish(r string) string {
	if v, ok := finishMap[r]; ok {
		return v
	}
	return "stop"
}

func textOrNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func numOrZero(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func sseWrite(w http.ResponseWriter, f http.Flusher, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(w, "data: %s\n\n", b)
	if f != nil {
		f.Flush()
	}
}

// reportCompletedTools fires an "end" event for every tool-result that appears
// in the incoming prompt history but has not been reported yet. fx executes
// tools between model turns, so a result for a call in the history means that
// call finished running.
func (s *Shim) reportCompletedTools(prompt []map[string]any) {
	argsByID := map[string]string{}
	for _, m := range prompt {
		role, _ := m["role"].(string)
		if role == "assistant" {
			if arr, ok := m["content"].([]any); ok {
				for _, p := range arr {
					pm, ok := p.(map[string]any)
					if !ok || pm["type"] != "tool-call" {
						continue
					}
					id, _ := pm["toolCallId"].(string)
					if id == "" {
						continue
					}
					switch v := pm["input"].(type) {
					case string:
						argsByID[id] = v
					default:
						if v != nil {
							b, _ := json.Marshal(v)
							argsByID[id] = string(b)
						}
					}
				}
			}
			continue
		}
		if role != "tool" {
			continue
		}
		parts, ok := m["content"].([]any)
		if !ok {
			parts = []any{m["content"]}
		}
		for _, p := range parts {
			pm, ok := p.(map[string]any)
			if !ok || pm["type"] != "tool-result" {
				continue
			}
			id, _ := pm["toolCallId"].(string)
			if id == "" || s.markDone(id) {
				continue
			}
			ev := ToolEvent{Phase: "end", ID: id, Status: "success", Args: argsByID[id]}
			if st, ok := pm["status"].(string); ok && st != "" {
				ev.Status = st
			}
			result := pm["output"]
			if result == nil {
				result = pm["result"]
			}
			ev.Output = truncateRunes(resultText(result), 400)
			s.emit(ev)
		}
	}
}

// markDone returns true if the id was already marked done.
func (s *Shim) markDone(id string) bool {
	s.doneMu.Lock()
	defer s.doneMu.Unlock()
	was := s.done[id]
	s.done[id] = true
	return was
}

func (s *Shim) emit(ev ToolEvent) {
	if s.OnToolEvent != nil {
		s.OnToolEvent(ev)
	}
}

// resultText extracts human-readable text from a tool-result payload. fx may
// send a plain string or a LanguageModelV2 content part like
// {"type":"text","value":"..."}.
func resultText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		var wrapper struct {
			Value string `json:"value"`
		}
		if json.Unmarshal([]byte(t), &wrapper) == nil && wrapper.Value != "" {
			return wrapper.Value
		}
		return t
	case map[string]any:
		if t["type"] == "text" {
			if s, ok := t["value"].(string); ok {
				return s
			}
		}
		b, _ := json.Marshal(t)
		return string(b)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
