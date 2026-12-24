package main

import (
	"fmt"
	"strings"
	"time"
)

const (
	// historyTTL retires conversation context: turns older than this
	// are dropped, so a chat left idle for half an hour starts fresh.
	historyTTL      = 30 * time.Minute
	maxHistoryTurns = 6
)

type historyTurn struct {
	at        time.Time
	user      string
	assistant string
}

// conversationHistory is the per-connection chat memory. The handler
// owns one per WebSocket connection and touches it only from the
// prompt loop (agent goroutines read a snapshot via messages()),
// so no locking is needed.
type conversationHistory struct {
	turns []historyTurn
}

func (h *conversationHistory) prune(now time.Time) {
	kept := h.turns[:0]
	for _, turn := range h.turns {
		if now.Sub(turn.at) < historyTTL {
			kept = append(kept, turn)
		}
	}
	h.turns = kept
	for len(h.turns) > maxHistoryTurns {
		h.turns = h.turns[1:]
	}
}

func (h *conversationHistory) add(now time.Time, user, assistant string) {
	h.prune(now)
	if strings.TrimSpace(user) == "" || strings.TrimSpace(assistant) == "" {
		return
	}
	h.turns = append(h.turns, historyTurn{at: now, user: user, assistant: assistant})
	h.prune(now)
}

// messages flattens the live turns into chat messages for /api/chat,
// oldest first, ready to sit between the system and current prompts.
func (h *conversationHistory) messages(now time.Time) []chatMessage {
	h.prune(now)
	var out []chatMessage
	for _, turn := range h.turns {
		out = append(out,
			chatMessage{Role: "user", Content: turn.user},
			chatMessage{Role: "assistant", Content: turn.assistant})
	}
	return out
}

// promptBlock renders the live turns as a plain-text preamble for
// /api/generate, which takes a single prompt string instead of
// messages. Empty when there is nothing worth remembering.
func (h *conversationHistory) promptBlock(now time.Time) string {
	h.prune(now)
	if len(h.turns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Previous conversation:\n")
	for _, turn := range h.turns {
		fmt.Fprintf(&b, "User: %s\nAssistant: %s\n", turn.user, turn.assistant)
	}
	return b.String() + "\n"
}
