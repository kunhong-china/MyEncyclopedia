package main

// End-to-end software verification: real HTTP/WebSocket handlers plus a
// mock Ollama. No Ollama, GPU, microphone, or speaker is required.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestEndToEndPromptThenToolThenDisconnect(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "Hello, ", Done: false})
		_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "friend!", Done: true})
	}))
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	// Health + dashboard are up before any client connects.
	for _, path := range []string{"/health", "/dashboard"} {
		resp, err := app.Client().Get(app.URL + path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %v, %v", path, resp, err)
		}
		resp.Body.Close()
	}

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	readUntilDone := func() string {
		var spoken string
		for {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var msg Message
			if err := conn.ReadJSON(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "response_done" {
				return spoken
			}
			if msg.Type == "response_token" {
				spoken += msg.Content
			}
		}
	}

	// 1. LLM path: streamed tokens then response_done.
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "Tell me a joke"}); err != nil {
		t.Fatal(err)
	}
	if got := readUntilDone(); got != "Hello, friend!" {
		t.Fatalf("LLM stream = %q", got)
	}

	// 2. Tool path on the same connection: no Ollama round-trip needed.
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "What is 9 * 9?"}); err != nil {
		t.Fatal(err)
	}
	if got := readUntilDone(); got != "The answer is 81." {
		t.Fatalf("tool answer = %q", got)
	}

	// 3. Disconnect drains the client registry.
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && server.clientCount() != 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if server.clientCount() != 0 {
		t.Fatalf("clientCount = %d after disconnect", server.clientCount())
	}
}

func TestCancelInterruptsSlowGeneration(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 50; i++ { // slow stream: one token per 150 ms
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "slow ", Done: false})
			if flusher != nil {
				flusher.Flush()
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

	readOne := func() Message {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read: %v", err)
		}
		return msg
	}

	// Start a slow generation, get one token, then cancel.
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "Tell me a long story"}); err != nil {
		t.Fatal(err)
	}
	if msg := readOne(); msg.Type != "response_token" || msg.Content != "slow " {
		t.Fatalf("first message = %+v, want slow token", msg)
	}
	if err := conn.WriteJSON(Message{Type: "cancel", Content: ""}); err != nil {
		t.Fatal(err)
	}
	// Cancelled stream must end with response_done, promptly.
	if msg := readOne(); msg.Type != "response_done" {
		t.Fatalf("after cancel = %+v, want response_done", msg)
	}
	// The next prompt is then answered (math fast path).
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "What is 9 * 9?"}); err != nil {
		t.Fatal(err)
	}
	if msg := readOne(); msg.Type != "response_token" || msg.Content != "The answer is 81." {
		t.Fatalf("math answer = %+v", msg)
	}
	if msg := readOne(); msg.Type != "response_done" {
		t.Fatalf("after math = %+v, want response_done", msg)
	}
}

func TestCancelInterruptsSlowToolDecision(t *testing.T) {
	// /api/chat blocks until the request context is cancelled (the
	// thinking model can take far longer than a voice interrupt
	// should tolerate); a cancel must end the stream promptly.
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/chat" {
			// Block like a slow thinking model; self-terminate so
			// httptest.Close() does not wait on this handler.
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		http.NotFound(w, r)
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

	readOne := func(timeout time.Duration) Message {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read: %v", err)
		}
		return msg
	}

	if err := conn.WriteJSON(Message{Type: "prompt", Content: "Write a very long story"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // let the agent phase start
	if err := conn.WriteJSON(Message{Type: "cancel", Content: ""}); err != nil {
		t.Fatal(err)
	}
	// Must be answered well before the old 30 s chat timeout.
	if msg := readOne(3 * time.Second); msg.Type != "response_done" {
		t.Fatalf("after cancel = %+v, want response_done", msg)
	}
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "What is 9 * 9?"}); err != nil {
		t.Fatal(err)
	}
	if msg := readOne(3 * time.Second); msg.Type != "response_token" || msg.Content != "The answer is 81." {
		t.Fatalf("math answer = %+v", msg)
	}
	if msg := readOne(3 * time.Second); msg.Type != "response_done" {
		t.Fatalf("after math = %+v, want response_done", msg)
	}
}

func TestEndToEndSecondPromptCarriesHistory(t *testing.T) {
	var recorded string
	ollama := chatMock(t, `{"message":{"role":"assistant","content":""},"done":true}`, &recorded)
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	readUntilDone := func() string {
		var spoken string
		for {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var msg Message
			if err := conn.ReadJSON(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "response_done" {
				return spoken
			}
			if msg.Type == "response_token" {
				spoken += msg.Content
			}
		}
	}

	if err := conn.WriteJSON(Message{Type: "prompt", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	if got := readUntilDone(); got != "It is sunny." {
		t.Fatalf("first answer = %q", got)
	}
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "how are you?"}); err != nil {
		t.Fatal(err)
	}
	_ = readUntilDone()
	for _, want := range []string{"Previous conversation:", "User: hello", "Assistant: It is sunny."} {
		if !strings.Contains(recorded, want) {
			t.Errorf("second generate prompt missing %q:\n%s", want, recorded)
		}
	}
}
