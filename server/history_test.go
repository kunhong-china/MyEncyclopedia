package main

import (
	"strings"
	"testing"
	"time"
)

func TestHistoryPromptBlockAndMessages(t *testing.T) {
	h := &conversationHistory{}
	now := time.Now()
	if got := h.promptBlock(now); got != "" {
		t.Errorf("empty history promptBlock = %q, want empty", got)
	}
	h.add(now, "What's the weather in Eastwood?", "Sunny, 24 degrees.")
	h.add(now, "And tomorrow?", "Partly cloudy, 26 degrees.")
	block := h.promptBlock(now)
	for _, want := range []string{"Previous conversation:", "User: What's the weather in Eastwood?",
		"Assistant: Sunny, 24 degrees.", "User: And tomorrow?", "Assistant: Partly cloudy, 26 degrees."} {
		if !strings.Contains(block, want) {
			t.Errorf("promptBlock missing %q:\n%s", want, block)
		}
	}
	msgs := h.messages(now)
	if len(msgs) != 4 || msgs[0].Role != "user" || msgs[1].Role != "assistant" ||
		msgs[2].Role != "user" || msgs[3].Role != "assistant" {
		t.Errorf("messages = %+v, want alternating user/assistant", msgs)
	}
}

func TestHistoryRetiresAfterTTL(t *testing.T) {
	h := &conversationHistory{}
	start := time.Now()
	h.add(start, "first question", "first answer")
	h.add(start.Add(29*time.Minute), "second question", "second answer")
	// 31 minutes after the first turn: it retires, the second stays.
	later := start.Add(31 * time.Minute)
	if got := h.promptBlock(later); strings.Contains(got, "first question") || !strings.Contains(got, "second question") {
		t.Errorf("promptBlock after TTL = %q", got)
	}
	// Past the TTL for everything: history is empty again.
	if got := h.promptBlock(start.Add(61 * time.Minute)); got != "" {
		t.Errorf("fully expired promptBlock = %q, want empty", got)
	}
}

func TestHistoryCapsTurns(t *testing.T) {
	h := &conversationHistory{}
	now := time.Now()
	for i := 0; i < maxHistoryTurns+2; i++ {
		h.add(now.Add(time.Duration(i)*time.Second), "q", "a")
	}
	if len(h.turns) != maxHistoryTurns {
		t.Errorf("turns = %d, want %d", len(h.turns), maxHistoryTurns)
	}
}

func TestHistorySkipsEmptyTurns(t *testing.T) {
	h := &conversationHistory{}
	h.add(time.Now(), "", "answer")
	h.add(time.Now(), "question", "  ")
	if len(h.turns) != 0 {
		t.Errorf("turns = %v, want none recorded", h.turns)
	}
}
