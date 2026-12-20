package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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

	client := NewOllamaClient(ollama.URL, "test-model")
	tokenChan := make(chan string, 8)
	errChan := make(chan error, 1)
	go client.Generate("hi", tokenChan, errChan)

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

	client := NewOllamaClient(endpoint, "test-model")
	tokenChan := make(chan string, 4)
	errChan := make(chan error, 1)
	go client.Generate("hi", tokenChan, errChan)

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
