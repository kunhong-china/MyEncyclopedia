package main

import (
	"encoding/json"
	"testing"
)

func TestGetEnvReturnsValueAndDefault(t *testing.T) {
	t.Setenv("JARVIS_TEST_KEY", "set-value")
	if got := getEnv("JARVIS_TEST_KEY", "fallback"); got != "set-value" {
		t.Fatalf("getEnv(set) = %q, want %q", got, "set-value")
	}
	t.Setenv("JARVIS_TEST_EMPTY", "")
	if got := getEnv("JARVIS_TEST_EMPTY", "fallback"); got != "fallback" {
		t.Fatalf("getEnv(empty) = %q, want fallback", got)
	}
}

func TestMessageJSONRoundTrip(t *testing.T) {
	orig := Message{Type: "response_token", Content: "hello"}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back != orig {
		t.Fatalf("round trip = %+v, want %+v", back, orig)
	}
}

func TestSchedulerStartsEmpty(t *testing.T) {
	if got := NewScheduler().GetCachedBriefing(); got != "" {
		t.Fatalf("initial briefing = %q, want empty", got)
	}
}
