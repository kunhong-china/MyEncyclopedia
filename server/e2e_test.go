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
