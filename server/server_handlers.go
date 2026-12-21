package main

import (
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// handleWebSocketWithBriefing manages WebSocket connections with briefing injection.
func (s *Server) handleWebSocketWithBriefing(w http.ResponseWriter, r *http.Request, scheduler *Scheduler) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("❌ Upgrade error: %v", err)
		return
	}
	defer conn.Close()

	clientAddr := r.RemoteAddr
	log.Printf("✅ Client connected: %s", clientAddr)

	s.mu.Lock()
	s.clients[conn] = true
	clientCount := len(s.clients)
	s.mu.Unlock()

	log.Printf("📊 Active clients: %d", clientCount)

	// Set read/write deadlines to prevent hung connections
	conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	conn.SetWriteDeadline(time.Now().Add(30 * time.Second))

	// Push cached briefing immediately on connection if it exists
	briefing := scheduler.GetCachedBriefing()
	if briefing != "" {
		msg := Message{
			Type:    "response_token",
			Content: "Good morning! Your daily briefing is ready:\n\n" + briefing,
		}
		if err := conn.WriteJSON(msg); err != nil {
			log.Printf("❌ Error sending briefing to %s: %v", clientAddr, err)
		}
	}

	// Main prompt handling loop
	for {
		// Reset read deadline for each message
		conn.SetReadDeadline(time.Now().Add(5 * time.Minute))

		var msg Message
		err := conn.ReadJSON(&msg)
		if err != nil {
			log.Printf("📴 Client %s disconnected: %v", clientAddr, err)
			break
		}

		if msg.Type == "prompt" {
			log.Printf("💬 [%s] Prompt: %s", clientAddr, msg.Content)
			if answer, ok := s.handleToolPrompt(msg.Content); ok {
				log.Printf("🧰 [%s] Answered by tool: %s", clientAddr, msg.Content)
				conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := conn.WriteJSON(Message{Type: "response_token", Content: answer}); err != nil {
					s.unregisterClient(conn)
					return
				}
				conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				_ = conn.WriteJSON(Message{Type: "response_done"})
				continue
			}

			effectivePrompt := msg.Content
			// Agent loop: let the model decide which tools it wants
			// (web_search, wikipedia, math) instead of matching prompt
			// strings. Each call is announced via a tool_use message so
			// the client can show what is happening while thinking.
			// Falls back to the plain prompt on error or no tool calls.
			if calls, err := s.ollamaClient.ChatWithTools(msg.Content); err == nil && len(calls) > 0 {
				var results []string
				for _, call := range calls {
					log.Printf("🧰 [%s] Tool: %s", clientAddr, toolUseLabel(call))
					conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
					if err := conn.WriteJSON(Message{Type: "tool_use", Content: toolUseLabel(call)}); err != nil {
						log.Printf("❌ Write error to %s: %v", clientAddr, err)
						s.cleanupClient(conn)
						return
					}
					if result, ok := s.executeToolCall(call); ok && result != "" {
						results = append(results, result)
					}
				}
				if len(results) > 0 {
					effectivePrompt = augmentPromptWithResults(msg.Content, results)
				}
			} else if augmented, ok := s.webSearchPrompt(msg.Content); ok {
				// Safety net: the model declined to call a tool, but
				// the prompt clearly needs fresh data (weather/news).
				log.Printf("🌐 [%s] Web search used (intent fallback) for: %s", clientAddr, msg.Content)
				effectivePrompt = augmented
			}

			tokenChan := make(chan string, 32)
			errChan := make(chan error, 1)

			go s.ollamaClient.Generate(effectivePrompt, tokenChan, errChan)

		streamLoop:
			for {
				select {
				case token, ok := <-tokenChan:
					if !ok {
						log.Printf("✅ [%s] Response complete", clientAddr)
						break streamLoop
					}

					respMsg := Message{Type: "response_token", Content: token}
					conn.SetWriteDeadline(time.Now().Add(10 * time.Second))

					if err := conn.WriteJSON(respMsg); err != nil {
						log.Printf("❌ Write error to %s: %v", clientAddr, err)
						s.cleanupClient(conn)
						return
					}

				case err := <-errChan:
					log.Printf("⚠️  [%s] Ollama error: %v", clientAddr, err)
					errMsg := Message{
						Type:    "system_info",
						Content: fmt.Sprintf("I encountered an error: %v. Please try again.", err),
					}
					conn.WriteJSON(errMsg)
					break streamLoop
				}
			}
			// Tell the client this stream is finished so it can flush TTS.
			if err := conn.WriteJSON(Message{Type: "response_done"}); err != nil {
				log.Printf("Error sending response_done to %s: %v", clientAddr, err)
			}
		}
	}

	s.cleanupClient(conn)
}

// registerClient tracks a connection; each connection is handled by its
// own goroutine, so prompts and streams never share state between clients.
func (s *Server) registerClient(conn *websocket.Conn) {
	s.mu.Lock()
	s.clients[conn] = true
	count := len(s.clients)
	s.mu.Unlock()
	log.Printf("📊 Active clients: %d", count)
}

func (s *Server) unregisterClient(conn *websocket.Conn) {
	s.mu.Lock()
	delete(s.clients, conn)
	count := len(s.clients)
	s.mu.Unlock()
	log.Printf("📊 Active clients: %d", count)
}

func (s *Server) clientCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

// cleanupClient is kept as a small alias for existing call sites.
func (s *Server) cleanupClient(conn *websocket.Conn) {
	s.unregisterClient(conn)
}
