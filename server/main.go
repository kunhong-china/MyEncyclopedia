package main

import (
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: isAllowedOrigin,
}

type Message struct {
	Type    string `json:"type"` // "prompt", "response_token", "system_info"
	Content string `json:"content"`
}

type Server struct {
	ollamaClient      *OllamaClient
	clients           map[*websocket.Conn]bool
	mu                sync.Mutex
	wikiBase          string
	visionModel       string
	httpClient        *http.Client
	visionHTTPClient  *http.Client
	moliBin           string
	webSearchEnabled  bool
	webSearchLocation string
}

func NewServer(ollamaEndpoint, ollamaModel string) *Server {
	return &Server{
		ollamaClient:      NewOllamaClient(ollamaEndpoint, ollamaModel, systemPromptFromEnv(time.Now())),
		clients:           make(map[*websocket.Conn]bool),
		wikiBase:          getEnv("WIKIPEDIA_BASE", "https://en.wikipedia.org"),
		visionModel:       getEnv("VISION_MODEL", ""),
		moliBin:           getEnv("MOLI_BIN", "moli"),
		webSearchEnabled:  getEnv("WEB_SEARCH_ENABLED", "true") != "false",
		webSearchLocation: getEnv("WEB_SEARCH_LOCATION", ""),
		httpClient:        &http.Client{Timeout: 10 * time.Second},
		// Vision goes to the (thinking) local model, which answers
		// far slower than the 10 s wiki fetches httpClient is for.
		// The deep-think fallback (num_predict=32768) has taken
		// ~4 min live, so the per-request timeout must exceed it.
		visionHTTPClient: &http.Client{Timeout: 360 * time.Second},
	}
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// isAllowedOrigin permits non-browser clients (no Origin header, e.g.
// the Python client) and localhost/LAN origins, but rejects arbitrary
// public web origins trying to drive the WebSocket.
func isAllowedOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	host, err := parseOriginHost(origin)
	if err != nil {
		return false
	}
	return isLocalOrLANHost(host)
}

func main() {
	// Configuration with environment variable support
	port := getEnv("JARVIS_PORT", ":8080")
	ollamaEndpoint := getEnv("OLLAMA_ENDPOINT", "http://localhost:11434")
	ollamaModel := getEnv("OLLAMA_MODEL", "muse_512k")

	server := NewServer(ollamaEndpoint, ollamaModel)
	scheduler := NewScheduler()

	// Start the background cron job
	scheduler.StartDailyCron(server)

	log.Printf("🚀 Jarvis Compute Node starting on %s...", port)
	log.Printf("📡 Ollama endpoint: %s (model: %s)", ollamaEndpoint, ollamaModel)
	if err := http.ListenAndServe(port, newRouter(server, scheduler)); err != nil {
		log.Fatal("ListenAndServe: ", err)
	}
}

// newRouter wires all HTTP/WebSocket routes. Extracted from main() so
// integration tests can serve the real handlers via httptest.
func newRouter(s *Server, scheduler *Scheduler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		s.handleWebSocketWithBriefing(w, r, scheduler)
	})
	mux.HandleFunc("/vision", s.handleVision)
	mux.HandleFunc("/dashboard", func(w http.ResponseWriter, r *http.Request) {
		s.handleDashboard(w, r, scheduler)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	return mux
}

func parseOriginHost(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return "", err
	}
	return u.Hostname(), nil
}

func isLocalOrLANHost(host string) bool {
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback() || addr.IsPrivate()
}
