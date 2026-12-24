package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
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

	// Per-connection conversation memory (see history.go); turns
	// older than 30 minutes are retired.
	history := &conversationHistory{}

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

	// One background reader owns all conn reads for the life of the
	// connection; the main loop owns all writes. That makes it possible
	// to notice a "cancel" message while a generation is streaming.
	msgChan := make(chan Message, 8)
	readerDone := make(chan error, 1)
	go func() {
		for {
			var msg Message
			conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
			if err := conn.ReadJSON(&msg); err != nil {
				readerDone <- err
				return
			}
			msgChan <- msg
		}
	}()

	var pending *Message
promptLoop:
	for {
		var msg Message
		if pending != nil {
			msg = *pending
			pending = nil
		} else {
			select {
			case err := <-readerDone:
				log.Printf("📴 Client %s disconnected: %v", clientAddr, err)
				break promptLoop
			case msg = <-msgChan:
			}
		}

		if msg.Type != "prompt" {
			// Stray cancel with no active generation; nothing to do.
			continue
		}

		log.Printf("💬 [%s] Prompt: %s", clientAddr, msg.Content)
		// Voice control for the pre-warm memory file; must run before
		// the cache, so e.g. "remove NBA news" is not served cached news.
		if answer, ok := scheduler.HandleMemoryPrompt(msg.Content); ok {
			log.Printf("🧠 [%s] Pre-warm memory updated by voice: %s", clientAddr, msg.Content)
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteJSON(Message{Type: "response_token", Content: answer}); err != nil {
				s.unregisterClient(conn)
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_ = conn.WriteJSON(Message{Type: "response_done"})
			continue
		}
		if answer, ok := s.handleToolPrompt(msg.Content); ok {
			log.Printf("🧰 [%s] Answered by tool: %s", clientAddr, msg.Content)
			history.add(time.Now(), msg.Content, answer)
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteJSON(Message{Type: "response_token", Content: answer}); err != nil {
				s.unregisterClient(conn)
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_ = conn.WriteJSON(Message{Type: "response_done"})
			continue
		}
		// Morning pre-warm cache: instant, no live search or model call.
		if answer, ok := scheduler.CachedNews(msg.Content); ok {
			log.Printf("📰 [%s] Answered from pre-warmed cache: %s", clientAddr, msg.Content)
			history.add(time.Now(), msg.Content, answer)
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := conn.WriteJSON(Message{Type: "response_token", Content: answer}); err != nil {
				s.unregisterClient(conn)
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_ = conn.WriteJSON(Message{Type: "response_done"})
			continue
		}

		// Agent phase runs in a goroutine so a cancel (or a fresh
		// prompt) arriving during the tool decision / tool execution
		// interrupts it immediately instead of waiting out the 30 s
		// chat timeout. The goroutine reports tool_use events and the
		// final effective prompt; this loop owns all conn writes.
		type agentEvent struct {
			kind   string // "tool_use" or "done"
			call   ToolCall
			prompt string
		}
		agentEvents := make(chan agentEvent, 8)
		agentCtx, cancelAgent := context.WithCancel(context.Background())
		go func() {
			send := func(ev agentEvent) bool {
				select {
				case agentEvents <- ev:
					return true
				case <-agentCtx.Done():
					return false
				}
			}
			if calls, err := s.ollamaClient.ChatWithTools(agentCtx, msg.Content, history.messages(time.Now())); err == nil && len(calls) > 0 {
				var results []string
				for _, call := range calls {
					if agentCtx.Err() != nil {
						return
					}
					if !send(agentEvent{kind: "tool_use", call: call}) {
						return
					}
					if result, ok := s.executeToolCall(agentCtx, call); ok && result != "" {
						results = append(results, result)
					}
				}
				if len(results) > 0 {
					send(agentEvent{kind: "done", prompt: augmentPromptWithResults(msg.Content, results)})
					return
				}
			}
			if agentCtx.Err() != nil {
				return
			}
			// Safety net: the model declined to call a tool, but
			// the prompt clearly needs fresh data (weather/news).
			if augmented, ok := s.webSearchPrompt(agentCtx, msg.Content); ok {
				send(agentEvent{kind: "done", prompt: augmented})
				return
			}
			send(agentEvent{kind: "done", prompt: msg.Content})
		}()

		var effectivePrompt string
		interrupted := false
	agentLoop:
		for {
			select {
			case err := <-readerDone:
				cancelAgent()
				log.Printf("📴 Client %s disconnected: %v", clientAddr, err)
				s.cleanupClient(conn)
				return
			case next := <-msgChan:
				if next.Type == "ping" {
					// Client keepalive; must not interrupt the agent.
					continue
				}
				if next.Type == "prompt" {
					pending = &next
				}
				cancelAgent()
				interrupted = true
				break agentLoop
			case ev := <-agentEvents:
				switch ev.kind {
				case "tool_use":
					log.Printf("🧰 [%s] Tool: %s", clientAddr, toolUseLabel(ev.call))
					conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
					if err := conn.WriteJSON(Message{Type: "tool_use", Content: toolUseLabel(ev.call)}); err != nil {
						log.Printf("❌ Write error to %s: %v", clientAddr, err)
						cancelAgent()
						s.cleanupClient(conn)
						return
					}
				case "done":
					effectivePrompt = ev.prompt
					break agentLoop
				}
			}
		}
		cancelAgent()
		if interrupted {
			// End the cancelled stream cleanly so the client can
			// resync and send its combined prompt.
			if err := conn.WriteJSON(Message{Type: "response_done"}); err != nil {
				log.Printf("Error sending response_done to %s: %v", clientAddr, err)
			}
			continue
		}

		tokenChan := make(chan string, 32)
		errChan := make(chan error, 1)
		genCtx, cancelGen := context.WithCancel(context.Background())
		go s.ollamaClient.Generate(genCtx, history.promptBlock(time.Now())+effectivePrompt, tokenChan, errChan)

		var spoken strings.Builder
		completed := false
	streamLoop:
		for {
			select {
			case err := <-readerDone:
				cancelGen()
				log.Printf("📴 Client %s disconnected: %v", clientAddr, err)
				s.cleanupClient(conn)
				return
			case next := <-msgChan:
				switch next.Type {
				case "cancel":
					log.Printf("🛑 [%s] Generation cancelled by client", clientAddr)
					cancelGen()
					break streamLoop
				case "prompt":
					// Client sent a new prompt mid-stream (interrupt);
					// handle it right after this stream's response_done.
					pending = &next
					log.Printf("⏭️  [%s] Prompt queued during generation", clientAddr)
					cancelGen()
					break streamLoop
				}
			case token, ok := <-tokenChan:
				if !ok {
					completed = true
					log.Printf("✅ [%s] Response complete", clientAddr)
					break streamLoop
				}
				spoken.WriteString(token)
				conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := conn.WriteJSON(Message{Type: "response_token", Content: token}); err != nil {
					log.Printf("❌ Write error to %s: %v", clientAddr, err)
					cancelGen()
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
		cancelGen()
		if completed {
			// Only record finished answers: a cancelled partial is
			// discarded in favour of the combined follow-up prompt.
			history.add(time.Now(), msg.Content, spoken.String())
		}
		// Tell the client this stream is finished so it can flush TTS.
		// Sent on cancel too, so the client can resync on a clean boundary.
		if err := conn.WriteJSON(Message{Type: "response_done"}); err != nil {
			log.Printf("Error sending response_done to %s: %v", clientAddr, err)
		}
	}
	// Reached only via the break above for a disconnect at the top of
	// the loop; the streamLoop paths use return directly.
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
