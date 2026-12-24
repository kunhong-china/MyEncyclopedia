package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGenerateStreamsTokensInOrder(t *testing.T) {
	lines := []OllamaResponse{
		{Response: "Hello ", Done: false},
		{Response: "world", Done: false},
		{Response: "!", Done: true},
	}
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, line := range lines {
			_ = json.NewEncoder(w).Encode(line)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}))
	defer ollama.Close()

	client := NewOllamaClient(ollama.URL, "test-model", "")
	tokenChan := make(chan string, 8)
	errChan := make(chan error, 1)
	go client.Generate(context.Background(), "hi", tokenChan, errChan)

	var got []string
	for token := range tokenChan {
		got = append(got, token)
	}
	want := []string{"Hello ", "world", "!"}
	if len(got) != len(want) {
		t.Fatalf("tokens = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("token %d = %q, want %q (all: %v)", i, got[i], want[i], got)
		}
	}
	select {
	case err := <-errChan:
		t.Fatalf("unexpected error: %v", err)
	default:
	}
}

func TestGenerateReportsConnectionErrorAndClosesChannel(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	endpoint := ollama.URL
	ollama.Close() // now unreachable

	client := NewOllamaClient(endpoint, "test-model", "")
	tokenChan := make(chan string, 4)
	errChan := make(chan error, 1)
	go client.Generate(context.Background(), "hi", tokenChan, errChan)

	select {
	case <-tokenChan:
		t.Fatal("expected channel close with no tokens")
	case <-errChan:
		// error reported, as required
	}
	if _, ok := <-tokenChan; ok {
		t.Fatal("token channel should be closed after error")
	}
}

func TestGenerateStopsOnContextCancel(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 50; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "slow ", Done: false})
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer ollama.Close()

	ctx, cancel := context.WithCancel(context.Background())
	client := NewOllamaClient(ollama.URL, "test-model", "")
	tokenChan := make(chan string, 8)
	errChan := make(chan error, 1)
	go client.Generate(ctx, "hi", tokenChan, errChan)

	select {
	case _, ok := <-tokenChan:
		if !ok {
			t.Fatal("token channel closed before first token")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no first token from slow mock")
	}
	cancel()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-tokenChan:
			if !ok {
				return // closed promptly after cancel: pass
			}
		case <-deadline:
			t.Fatal("Generate did not return promptly after cancel")
		}
	}
}

func TestGenerateSendsSystemPrompt(t *testing.T) {
	var got OllamaRequest
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "ok", Done: true})
	}))
	defer ollama.Close()

	client := NewOllamaClient(ollama.URL, "test-model", "You are Jarvis.")
	tokenChan := make(chan string, 4)
	errChan := make(chan error, 1)
	go client.Generate(context.Background(), "hi", tokenChan, errChan)
	for range tokenChan {
	}
	select {
	case err := <-errChan:
		t.Fatalf("unexpected error: %v", err)
	default:
	}
	if got.System != "You are Jarvis." {
		t.Errorf("system = %q, want %q", got.System, "You are Jarvis.")
	}
}
