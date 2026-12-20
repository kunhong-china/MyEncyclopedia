package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMathAnswer(t *testing.T) {
	cases := []struct {
		prompt string
		want   string
	}{
		{"What is 2 + 3 * 4?", "The answer is 14."},
		{"(2 + 3) * 4", "The answer is 20."},
		{"calculate 12 / 3", "The answer is 4."},
		{"-5 + 2", "The answer is -3."},
		{"2.5 * 4", "The answer is 10."},
		{"2 ^ 3", "The answer is 8."},
		{"10 % 3", "The answer is 1."},
		{"2 x 3", "The answer is 6."},
	}
	for _, c := range cases {
		got, ok := mathAnswer(c.prompt)
		if !ok || got != c.want {
			t.Errorf("mathAnswer(%q) = %q, %v; want %q, true", c.prompt, got, ok, c.want)
		}
	}
}

func TestMathAnswerRejectsNonMath(t *testing.T) {
	for _, prompt := range []string{"hello", "What is the capital of France?", "2 + ", "What is up?", ""} {
		if got, ok := mathAnswer(prompt); ok {
			t.Errorf("mathAnswer(%q) = %q, true; want not handled", prompt, got)
		}
	}
	if got, ok := mathAnswer("1 / 0"); !ok || !strings.Contains(got, "zero") {
		t.Errorf("division by zero = %q, %v; want handled friendly error", got, ok)
	}
}

func TestWikipediaTopicExtraction(t *testing.T) {
	cases := map[string]string{
		"Tell me about Photosynthesis":   "Photosynthesis",
		"Who is Marie Curie?":            "Marie Curie",
		"Wikipedia: Solar System":        "Solar System",
		"search wikipedia for the Moon":  "the Moon",
		"What is the capital of France?": "the capital of France",
	}
	for prompt, want := range cases {
		got, ok := wikipediaTopic(prompt)
		if !ok || got != want {
			t.Errorf("wikipediaTopic(%q) = %q, %v; want %q", prompt, got, ok, want)
		}
	}
	if _, ok := wikipediaTopic("hello there"); ok {
		t.Error("plain chat should not be a Wikipedia lookup")
	}
}

func TestFetchWikipediaSummary(t *testing.T) {
	wiki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/Moon") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"title": "Moon", "extract": "The Moon is Earth's only natural satellite.",
		})
	}))
	defer wiki.Close()

	got, ok := fetchWikipediaSummary(wiki.Client(), wiki.URL, "Moon")
	if !ok || !strings.Contains(got, "The Moon is Earth's only natural satellite.") {
		t.Fatalf("fetchWikipediaSummary = %q, %v", got, ok)
	}
	if _, ok := fetchWikipediaSummary(wiki.Client(), wiki.URL, "Nope"); ok {
		t.Error("404 summary should fall back to the LLM")
	}
}

func TestHandlerUsesMathToolWithoutOllama(t *testing.T) {
	server := NewServer("http://127.0.0.1:1", "unused") // Ollama unreachable
	server.wikiBase = ""                                // tools: math only
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "What is 6 * 7?"}); err != nil {
		t.Fatal(err)
	}
	var spoken string
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type == "response_done" {
			break
		}
		if msg.Type == "response_token" {
			spoken += msg.Content
		}
	}
	if spoken != "The answer is 42." {
		t.Fatalf("spoken = %q, want math answer", spoken)
	}
}
