package main

import (
	"strings"
	"testing"
	"time"
)

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		t.Fatalf("bad test date %q: %v", value, err)
	}
	return parsed
}

func TestAgePhrase(t *testing.T) {
	born := mustTime(t, "2026-11-24")
	cases := []struct {
		now  string
		want string
	}{
		{"2026-11-24", "brand new"},
		{"2026-12-23", "brand new"}, // birthday not reached yet
		{"2026-12-24", "about one month old"},
		{"2027-01-24", "about 2 months old"},
		{"2027-10-24", "about 11 months old"},
		{"2027-11-24", "about one year old"},
		{"2028-11-24", "about 2 years old"},
	}
	for _, tc := range cases {
		if got := agePhrase(born, mustTime(t, tc.now)); got != tc.want {
			t.Errorf("agePhrase(now=%s) = %q, want %q", tc.now, got, tc.want)
		}
	}
}

func TestBuildSystemPromptDefaults(t *testing.T) {
	got := buildSystemPrompt("Jarvis", "2026-11-24", mustTime(t, "2026-12-24"))
	for _, want := range []string{"Jarvis", "November 24, 2026", "about one month old", "Project Jarvis"} {
		if !strings.Contains(got, want) {
			t.Errorf("system prompt %q missing %q", got, want)
		}
	}
}

func TestBuildSystemPromptInvalidBirthdayFallsBack(t *testing.T) {
	got := buildSystemPrompt("", "not-a-date", mustTime(t, "2026-12-24"))
	if !strings.Contains(got, "Jarvis") || !strings.Contains(got, "November 24, 2026") {
		t.Errorf("fallback prompt = %q", got)
	}
}

func TestSystemPromptFromEnvOverride(t *testing.T) {
	t.Setenv("AGENT_SYSTEM_PROMPT", "You are a test bot.")
	if got := systemPromptFromEnv(mustTime(t, "2026-12-24")); got != "You are a test bot." {
		t.Errorf("override = %q", got)
	}
}
