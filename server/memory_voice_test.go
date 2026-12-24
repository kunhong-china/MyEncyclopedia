package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func seededMemoryScheduler(t *testing.T) *Scheduler {
	t.Helper()
	s := NewScheduler()
	s.memoryPath = filepath.Join(t.TempDir(), "prewarm.json")
	if _, _, _, err := loadPrewarmMemoryFile(s.memoryPath); err != nil {
		t.Fatal(err)
	}
	s.loadPrewarmMemory()
	return s
}

func TestHandleMemoryPromptAddAndRemove(t *testing.T) {
	s := seededMemoryScheduler(t)
	if got, ok := s.HandleMemoryPrompt("add football to pre-warm"); !ok || !strings.Contains(strings.ToLower(got), "football news") {
		t.Fatalf("add = %q,%v", got, ok)
	}
	if got, ok := s.HandleMemoryPrompt("remove football from pre-warm"); !ok || !strings.Contains(strings.ToLower(got), "removed") {
		t.Fatalf("remove = %q,%v", got, ok)
	}
	if got, ok := s.HandleMemoryPrompt("add NBA news"); !ok || !strings.Contains(got, "already pre-warming") {
		t.Fatalf("duplicate add = %q,%v", got, ok)
	}
	if got, ok := s.HandleMemoryPrompt("remove quantum physics"); ok {
		t.Fatalf("unknown bare remove should fall through, got %q", got)
	}
	topics, _, _, err := loadPrewarmMemoryFile(s.memoryPath)
	if err != nil || len(topics) != len(defaultNewsTopicIDs) {
		t.Fatalf("file should be back to defaults after add/remove, got %d topics err=%v", len(topics), err)
	}
}

func TestHandleMemoryPromptTimeAndLocation(t *testing.T) {
	s := seededMemoryScheduler(t)
	if got, ok := s.HandleMemoryPrompt("pre-warm at 6"); !ok || !strings.Contains(got, "06:00") {
		t.Fatalf("set time = %q,%v", got, ok)
	}
	if _, hour, minute, err := parsePrewarmMemory(mustRead(t, s.memoryPath)); err != nil || hour != 6 || minute != 0 {
		t.Fatalf("file time = %02d:%02d err=%v", hour, minute, err)
	}
	if got, ok := s.HandleMemoryPrompt("set local news to Sydney"); !ok || !strings.Contains(got, "Sydney") {
		t.Fatalf("set location = %q,%v", got, ok)
	}
	topics, _, _, err := parsePrewarmMemory(mustRead(t, s.memoryPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range topics {
		if topic.ID == "local" && !strings.Contains(strings.ToLower(topic.SearchQuery), "sydney") {
			t.Errorf("local query should use Sydney: %+v", topic)
		}
	}
	if got, ok := s.HandleMemoryPrompt("pre-warm at 25"); !ok || !strings.Contains(got, "didn't understand") {
		t.Fatalf("invalid time = %q,%v", got, ok)
	}
}

func TestHandleMemoryPromptListAndNonCommands(t *testing.T) {
	s := seededMemoryScheduler(t)
	if got, ok := s.HandleMemoryPrompt("what topics are pre-warmed?"); !ok || !strings.Contains(got, "NBA news") || !strings.Contains(got, "05:30") {
		t.Fatalf("list = %q,%v", got, ok)
	}
	for _, prompt := range []string{"What's the weather?", "Tell me about China", "What is 6 * 7?"} {
		if got, ok := s.HandleMemoryPrompt(prompt); ok {
			t.Errorf("non-memory prompt %q should fall through, got %q", prompt, got)
		}
	}
}

func TestMemoryCommandOverWebSocket(t *testing.T) {
	s := seededMemoryScheduler(t)
	srv := NewServer("http://127.0.0.1:1", "test")
	app := httptest.NewServer(newRouter(srv, s))
	defer app.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "add football to pre-warm"}); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var msg Message
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "response_token" || !strings.Contains(strings.ToLower(msg.Content), "football news") {
		t.Fatalf("first message = %+v, want instant confirmation", msg)
	}
	_ = conn.ReadJSON(&msg)
	if msg.Type != "response_done" {
		t.Fatalf("second message = %+v, want response_done", msg)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
