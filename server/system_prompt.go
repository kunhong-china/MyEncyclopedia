package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	defaultAgentName     = "Jarvis"
	defaultAgentBirthday = "2026-11-24"
)

// systemPromptFromEnv builds the agent's identity system prompt from
// AGENT_SYSTEM_PROMPT (verbatim override), or AGENT_NAME /
// AGENT_BIRTHDAY (defaults: Jarvis, born 2026-11-24). The age is
// computed from the birthday at startup so the prompt stays accurate
// instead of going stale.
func systemPromptFromEnv(now time.Time) string {
	if override := strings.TrimSpace(os.Getenv("AGENT_SYSTEM_PROMPT")); override != "" {
		return override
	}
	return buildSystemPrompt(
		getEnv("AGENT_NAME", defaultAgentName),
		getEnv("AGENT_BIRTHDAY", defaultAgentBirthday),
		now,
	)
}

func buildSystemPrompt(name, birthday string, now time.Time) string {
	born, err := time.Parse("2006-01-02", strings.TrimSpace(birthday))
	if err != nil {
		born, _ = time.Parse("2006-01-02", defaultAgentBirthday)
	}
	if strings.TrimSpace(name) == "" {
		name = defaultAgentName
	}
	return fmt.Sprintf(
		"You are %s, a home voice assistant built as part of Project Jarvis. "+
			"You were born on %s (%s). Keep replies short and natural for "+
			"speaking aloud, reply in the same language as the user, and say "+
			"honestly when you don't know something.",
		name, born.Format("January 2, 2006"), agePhrase(born, now))
}

func agePhrase(born, now time.Time) string {
	months := (now.Year()-born.Year())*12 + int(now.Month()) - int(born.Month())
	if now.Day() < born.Day() {
		months--
	}
	switch {
	case months <= 0:
		return "brand new"
	case months == 1:
		return "about one month old"
	case months < 12:
		return fmt.Sprintf("about %d months old", months)
	case months < 24:
		return "about one year old"
	default:
		return fmt.Sprintf("about %d years old", months/12)
	}
}
