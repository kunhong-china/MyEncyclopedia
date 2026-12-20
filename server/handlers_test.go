package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestIsAllowedOrigin(t *testing.T) {
	cases := []struct {
		origin string
		want   bool
	}{
		{"", true},                          // non-browser client
		{"http://localhost:8080", true},     //
		{"http://127.0.0.1:3000", true},     //
		{"http://192.168.1.10:3000", true},  // LAN client
		{"http://10.0.0.5", true},           // LAN client
		{"http://172.16.0.5", true},         // LAN client
		{"https://evil.example.com", false}, //
		{"http://203.0.113.9", false},       // public IP
		{"not a url", false},                //
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", "/ws", nil)
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		if got := isAllowedOrigin(req); got != c.want {
			t.Errorf("isAllowedOrigin(%q) = %v, want %v", c.origin, got, c.want)
		}
	}
}

func TestRegisterUnregisterClientCount(t *testing.T) {
	s := NewServer("http://localhost:1", "m")
	if s.clientCount() != 0 {
		t.Fatalf("initial count = %d", s.clientCount())
	}
	// nil *Conn is a valid map key and exercises only the counting logic.
	s.registerClient(nil)
	if s.clientCount() != 1 {
		t.Fatalf("count after register = %d", s.clientCount())
	}
	s.unregisterClient(nil)
	if s.clientCount() != 0 {
		t.Fatalf("count after unregister = %d", s.clientCount())
	}
}

func TestHealthEndpoint(t *testing.T) {
	rec := httptest.NewRecorder()
	newRouter(NewServer("http://localhost:1", "m"), NewScheduler()).ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
		t.Fatalf("health = %d %q", rec.Code, rec.Body.String())
	}
}

func mockOllama(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, line := range []OllamaResponse{
			{Response: "Hello ", Done: false},
			{Response: "world!", Done: true},
		} {
			_ = json.NewEncoder(w).Encode(line)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}))
}

func TestTwoClientsConcurrentPrompts(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	server := NewServer(ollama.URL, "test-model")
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()
	wsURL := "ws" + strings.TrimPrefix(app.URL, "http") + "/ws"

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close()
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteJSON(Message{Type: "prompt", Content: "hi"}); err != nil {
				errs <- err
				return
			}
			var spoken string
			for {
				var msg Message
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				if err := conn.ReadJSON(&msg); err != nil {
					errs <- err
					return
				}
				if msg.Type == "response_done" {
					break
				}
				if msg.Type == "response_token" {
					spoken += msg.Content
				}
			}
			if spoken != "Hello world!" {
				errs <- errStream{client: id, got: spoken}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// Both connections are closed; the count must drain back to zero.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && server.clientCount() != 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if server.clientCount() != 0 {
		t.Fatalf("clientCount after disconnect = %d, want 0", server.clientCount())
	}
}

type errStream struct {
	client int
	got    string
}

func (e errStream) Error() string { return "client got " + e.got }
