package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// chatMock responds to /api/chat with the given raw JSON body and to
// /api/generate by streaming canned tokens, recording the prompt it
// received (when non-nil).
func chatMock(t *testing.T, chatBody string, recorded *string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/chat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(chatBody))
		case "/api/generate":
			var req OllamaRequest
			if recorded != nil {
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				*recorded = req.Prompt
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			for _, line := range []OllamaResponse{
				{Response: "It is ", Done: false},
				{Response: "sunny.", Done: true},
			} {
				_ = json.NewEncoder(w).Encode(line)
			}
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestChatWithToolsParsesObjectAndStringArguments(t *testing.T) {
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"","tool_calls":[
		{"id":"1","function":{"name":"web_search","arguments":{"query":"Sydney weather tomorrow"}}},
		{"id":"2","function":{"name":"math","arguments":"{\"expression\":\"6 * 7\"}"}}
	]},"done":true}`, nil)
	defer ollama.Close()

	calls, err := NewOllamaClient(ollama.URL, "test", "").ChatWithTools(context.Background(), "weather and maths?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %+v, want 2", calls)
	}
	if calls[0].Name != "web_search" || calls[0].Arguments["query"] != "Sydney weather tomorrow" {
		t.Errorf("first call = %+v", calls[0])
	}
	if calls[1].Name != "math" || calls[1].Arguments["expression"] != "6 * 7" {
		t.Errorf("string-encoded arguments not decoded: %+v", calls[1])
	}
}

func TestChatWithToolsNoCalls(t *testing.T) {
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"ha ha"},"done":true}`, nil)
	defer ollama.Close()
	calls, err := NewOllamaClient(ollama.URL, "test", "").ChatWithTools(context.Background(), "Tell me a joke", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("calls = %+v, want none", calls)
	}
}

func TestChatWithToolsHTTPError(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ollama.Close()
	if _, err := NewOllamaClient(ollama.URL, "test", "").ChatWithTools(context.Background(), "hi", nil); err == nil {
		t.Error("expected error on HTTP 500")
	}
}

func TestExecuteToolCallMathAndUnknown(t *testing.T) {
	s := NewServer("http://127.0.0.1:1", "test")
	if got, ok := s.executeToolCall(context.Background(), ToolCall{Name: "math", Arguments: map[string]string{"expression": "6 * 7"}}); !ok || got != "The answer is 42." {
		t.Errorf("math = %q ok=%v", got, ok)
	}
	if _, ok := s.executeToolCall(context.Background(), ToolCall{Name: "nope", Arguments: map[string]string{}}); ok {
		t.Error("unknown tool should report not ok")
	}
	if _, ok := s.executeToolCall(context.Background(), ToolCall{Name: "web_search", Arguments: map[string]string{}}); ok {
		t.Error("empty query should report not ok")
	}
}

func TestExecuteToolCallWebSearchUsesMoli(t *testing.T) {
	s := NewServer("http://127.0.0.1:1", "test")
	s.moliBin = writeFakeMoli(t, ddgFixture, 0)
	s.webSearchEnabled = true
	got, ok := s.executeToolCall(context.Background(), ToolCall{Name: "web_search", Arguments: map[string]string{"query": "Sydney weather"}})
	if !ok {
		t.Fatal("expected web_search to succeed with fake moli")
	}
	if !strings.Contains(got, "Sunny on Tuesday") {
		t.Errorf("tool result missing fixture content: %s", got)
	}
}

func TestToolUseLabel(t *testing.T) {
	cases := []struct {
		call ToolCall
		want string
	}{
		{ToolCall{Name: "web_search", Arguments: map[string]string{"query": "NBN news"}}, "Searching the web for: NBN news"},
		{ToolCall{Name: "wikipedia", Arguments: map[string]string{"topic": "Sydney"}}, "Looking up Wikipedia: Sydney"},
		{ToolCall{Name: "math", Arguments: map[string]string{"expression": "6 * 7"}}, "Calculating: 6 * 7"},
		{ToolCall{Name: "other"}, "Using tool: other"},
	}
	for _, c := range cases {
		if got := toolUseLabel(c.call); got != c.want {
			t.Errorf("toolUseLabel(%+v) = %q, want %q", c.call, got, c.want)
		}
	}
}

func TestPingDuringAgentPhaseDoesNotInterrupt(t *testing.T) {
	// Slow /api/chat so the ping lands while the agent phase is
	// still running; the answer must still stream through.
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/chat":
			time.Sleep(300 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"hi"},"done":true}`))
		case "/api/generate":
			w.Header().Set("Content-Type", "application/x-ndjson")
			for _, line := range []OllamaResponse{
				{Response: "It is ", Done: false},
				{Response: "sunny.", Done: true},
			} {
				_ = json.NewEncoder(w).Encode(line)
			}
		}
	}))
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.WriteJSON(Message{Type: "prompt", Content: "Tell me a joke"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(Message{Type: "ping", Content: ""}); err != nil {
		t.Fatal(err)
	}
	var spoken string
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read: %v", err)
		}
		if msg.Type == "response_token" {
			spoken += msg.Content
		}
		if msg.Type == "response_done" {
			break
		}
	}
	if spoken != "It is sunny." {
		t.Fatalf("spoken = %q, want %q (ping must not interrupt)", spoken, "It is sunny.")
	}
}

func TestAgentLoopSendsToolUseBeforeTokens(t *testing.T) {
	var recorded string
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"","tool_calls":[
		{"id":"1","function":{"name":"web_search","arguments":{"query":"Sydney weather"}}}
	]},"done":true}`, &recorded)
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	server.moliBin = writeFakeMoli(t, ddgFixture, 0)
	server.webSearchEnabled = true
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.WriteJSON(Message{Type: "prompt", Content: "What's the weather in Sydney?"}); err != nil {
		t.Fatal(err)
	}

	var types []string
	var spoken string
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read: %v", err)
		}
		types = append(types, msg.Type)
		switch msg.Type {
		case "response_token":
			spoken += msg.Content
		case "tool_use":
			if !strings.HasPrefix(msg.Content, "Searching the web for:") {
				t.Errorf("tool_use content = %q", msg.Content)
			}
		case "response_done":
			goto done
		}
	}
done:
	if len(types) < 3 || types[0] != "tool_use" {
		t.Fatalf("message order = %v, want tool_use first", types)
	}
	if spoken != "It is sunny." {
		t.Fatalf("spoken = %q", spoken)
	}
	if !strings.Contains(recorded, "Sunny on Tuesday") || !strings.Contains(recorded, "What's the weather in Sydney?") {
		t.Errorf("generate prompt missing question/tool results: %s", recorded)
	}
}

func TestAgentLoopIntentFallbackWhenNoToolCalls(t *testing.T) {
	var recorded string
	// Model makes no tool calls (e.g. a location-less weather query).
	ollama := chatMock(t, `{"message":{"role":"assistant","content":""},"done":true}`, &recorded)
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	server.moliBin = writeFakeMoli(t, ddgFixture, 0)
	server.webSearchEnabled = true
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "What's the weather like in the next 2 days?"}); err != nil {
		t.Fatal(err)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type == "tool_use" {
			t.Fatalf("fallback must not emit tool_use, got %q", msg.Content)
		}
		if msg.Type == "response_done" {
			break
		}
	}
	if !strings.Contains(recorded, "Sunny on Tuesday") {
		t.Errorf("fallback prompt missing search results: %s", recorded)
	}
}

func TestChatWithToolsStopsOnContextCancel(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Block like a slow model; self-terminate so Close() returns.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer ollama.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := NewOllamaClient(ollama.URL, "test", "").ChatWithTools(ctx, "hi", nil)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("expected error after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ChatWithTools did not return after context cancel")
	}
}

func TestChatWithToolsSendsSystemMessageFirst(t *testing.T) {
	var got chatRequest
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":""},"done":true}`))
	}))
	defer ollama.Close()

	if _, err := NewOllamaClient(ollama.URL, "test", "You are Jarvis.").ChatWithTools(context.Background(), "hi", nil); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("messages = %+v, want system + user", got.Messages)
	}
	if got.Messages[0].Role != "system" || got.Messages[0].Content != "You are Jarvis." {
		t.Errorf("first message = %+v, want system persona", got.Messages[0])
	}
	if got.Messages[1].Role != "user" || got.Messages[1].Content != "hi" {
		t.Errorf("second message = %+v, want user prompt", got.Messages[1])
	}
}
