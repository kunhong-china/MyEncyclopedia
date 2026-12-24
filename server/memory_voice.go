package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Voice control for the pre-warm memory file. Speech arrives as a
// plain WS prompt, so commands are parsed deterministically (like
// handleToolPrompt) before the cache/agent phases: e.g. "add football
// to pre-warm", "remove tech news", "pre-warm at 6", "set local news
// to Sydney", "what topics are pre-warmed?". Changes are written to
// memory/prewarm.json atomically and reloaded immediately.

var (
	prewarmTimeRe   = regexp.MustCompile(`(?:pre[ -]?warm|prewarm)\s+(?:time\s+(?:to\s+)?|at\s*)(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b`)
	prewarmRemoveRe = regexp.MustCompile(`^(?:remove|delete|take)\s+(.+?)\s+(?:from|off)\s+(?:the\s+)?(?:pre[ -]?warm|prewarm|morning news)\b`)
	prewarmStopRe   = regexp.MustCompile(`^(?:stop|don'?t|do not)\s+(?:pre[ -]?warm|prewarm)\s+(?:the\s+)?(.+)$`)
	prewarmAddRe    = regexp.MustCompile(`^(?:add|include|also pre[ -]?warm)\s+(.+?)\s+(?:to|in)\s+(?:the\s+)?(?:pre[ -]?warm|prewarm|morning news)\b`)
	prewarmTopicRe  = regexp.MustCompile(`^(?:remember to\s+)?pre[ -]?warm\s+(?:the\s+)?(.+?)\s*news?\s*$`)
	prewarmLocalRe  = regexp.MustCompile(`^(?:set\s+)?local(?:\s+news)?\s+(?:for|in|to)\s+(.+)$`)
	prewarmAreaRe   = regexp.MustCompile(`^my\s+(?:local\s+)?area\s+is\s+(.+)$`)
)

func readPrewarmMemory(path string) (prewarmMemory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return prewarmMemory{}, err
		}
		if seedErr := seedPrewarmMemory(path); seedErr != nil {
			return prewarmMemory{}, seedErr
		}
		data, err = os.ReadFile(path)
	}
	var memory prewarmMemory
	if err := json.Unmarshal(data, &memory); err != nil {
		return prewarmMemory{}, err
	}
	return memory, nil
}

func writePrewarmMemory(path string, memory prewarmMemory) error {
	data, err := json.MarshalIndent(memory, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func cleanTopicPhrase(phrase string) string {
	phrase = strings.TrimSpace(strings.Trim(phrase, "?!."))
	phrase = strings.TrimPrefix(strings.ToLower(phrase), "the ")
	return strings.TrimSpace(phrase)
}

func titleCaseLabel(phrase string) string {
	words := strings.Fields(phrase)
	for i, word := range words {
		if word != "" {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	return strings.Join(words, " ")
}

// resolveSpokenTopic maps a spoken phrase ("NBA news", "Chinese",
// "stock market") to a topic ID, preferring built-ins.
func resolveSpokenTopic(phrase string) (id, label string, builtin bool) {
	clean := cleanTopicPhrase(phrase)
	key := strings.TrimSuffix(clean, " news")
	aliases := map[string]string{
		"chinese": "china", "australian": "australia", "basketball": "nba",
		"stock market": "financial", "share market": "financial", "markets": "financial",
		"finance": "financial", "technology": "tech", "international": "world",
	}
	if alias, ok := aliases[key]; ok {
		key = alias
	}
	if topic, ok := builtinTopic(key); ok {
		return topic.ID, topic.Label, true
	}
	label = titleCaseLabel(key)
	if !strings.HasSuffix(strings.ToLower(label), "news") {
		label += " news"
	}
	return slugify(key), label, false
}

func entryTopicID(raw json.RawMessage) string {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		id, _, _ := resolveSpokenTopic(name)
		return id
	}
	var obj memoryTopic
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	if obj.ID != "" {
		return slugify(obj.ID)
	}
	id, _, _ := resolveSpokenTopic(obj.Label)
	return id
}

func memoryTopicFor(id, label string, location string) memoryTopic {
	if topic, ok := builtinTopic(id); ok {
		return memoryTopic{ID: topic.ID, Label: topic.Label, Keywords: topic.Keywords, SearchQuery: topic.SearchQuery}
	}
	derived := NewsTopic{
		ID: id, Label: label,
		Keywords:    derivedKeywords(strings.ToLower(label)),
		SearchQuery: strings.ToLower(label) + " today",
	}
	derived = applyLocalLocation(derived, location)
	return memoryTopic{ID: derived.ID, Label: derived.Label, Keywords: derived.Keywords, SearchQuery: derived.SearchQuery}
}

// HandleMemoryPrompt answers (and applies) a spoken pre-warm memory
// command, returning ("", false) for anything that is not one.
func (s *Scheduler) HandleMemoryPrompt(prompt string) (string, bool) {
	if s.memoryPath == "" {
		return "", false
	}
	lower := strings.ToLower(strings.TrimSpace(strings.Trim(prompt, "?!. ")))
	if lower == "" {
		return "", false
	}

	// Listing is read-only; answer from the loaded state.
	if strings.Contains(lower, "pre-warm") || strings.Contains(lower, "prewarm") || strings.Contains(lower, "morning news") {
		if strings.Contains(lower, "what") || strings.Contains(lower, "list") || strings.Contains(lower, "show") {
			s.mu.RLock()
			topics := append([]NewsTopic(nil), s.topics...)
			hour, minute := s.prewarmHour, s.prewarmMinute
			s.mu.RUnlock()
			if len(topics) == 0 {
				return "", false
			}
			labels := make([]string, 0, len(topics))
			for _, topic := range topics {
				labels = append(labels, topic.Label)
			}
			return fmt.Sprintf("Your morning pre-warm topics are: %s. Pre-warming at %02d:%02d.", strings.Join(labels, ", "), hour, minute), true
		}
	}

	memory, err := readPrewarmMemory(s.memoryPath)
	if err != nil {
		return "", false
	}

	if m := prewarmTimeRe.FindStringSubmatch(lower); m != nil {
		hour, _ := strconv.Atoi(m[1])
		minute := 0
		if m[2] != "" {
			minute, _ = strconv.Atoi(m[2])
		}
		if m[3] == "pm" && hour < 12 {
			hour += 12
		}
		if m[3] == "am" && hour == 12 {
			hour = 0
		}
		if hour > 23 || minute > 59 {
			return "Sorry, I didn't understand that pre-warm time. Try something like \"pre-warm at 6\".", true
		}
		memory.PrewarmTime = fmt.Sprintf("%02d:%02d", hour, minute)
		if err := writePrewarmMemory(s.memoryPath, memory); err != nil {
			return "Sorry, I couldn't save that pre-warm time.", true
		}
		s.loadPrewarmMemory()
		return fmt.Sprintf("Done — pre-warming at %02d:%02d.", hour, minute), true
	}

	if m := prewarmLocalRe.FindStringSubmatch(lower); m != nil {
		location := strings.TrimSpace(strings.Trim(m[1], " ,"))
		if location == "" {
			return "Which place should local news use?", true
		}
		memory.Location = location
		if err := writePrewarmMemory(s.memoryPath, memory); err != nil {
			return "Sorry, I couldn't save that location.", true
		}
		s.loadPrewarmMemory()
		return fmt.Sprintf("Done — local news will use %s.", titleCaseLabel(location)), true
	}
	if m := prewarmAreaRe.FindStringSubmatch(lower); m != nil {
		memory.Location = strings.TrimSpace(strings.Trim(m[1], " ,"))
		if err := writePrewarmMemory(s.memoryPath, memory); err != nil {
			return "Sorry, I couldn't save that location.", true
		}
		s.loadPrewarmMemory()
		return fmt.Sprintf("Done — local news will use %s.", titleCaseLabel(memory.Location)), true
	}

	// Remove before add: "remove X from pre-warm" also contains "pre-warm".
	for _, re := range []*regexp.Regexp{prewarmRemoveRe, prewarmStopRe} {
		if m := re.FindStringSubmatch(lower); m != nil {
			id, label, _ := resolveSpokenTopic(m[1])
			kept := memory.Topics[:0]
			found := false
			for _, raw := range memory.Topics {
				if entryTopicID(raw) == id {
					found = true
					continue
				}
				kept = append(kept, raw)
			}
			if !found {
				return fmt.Sprintf("%s isn't in your pre-warm topics.", label), true
			}
			memory.Topics = kept
			if err := writePrewarmMemory(s.memoryPath, memory); err != nil {
				return "Sorry, I couldn't update your pre-warm topics.", true
			}
			s.loadPrewarmMemory()
			return fmt.Sprintf("Done — removed %s from your pre-warm topics.", label), true
		}
	}

	var phrase string
	if m := prewarmAddRe.FindStringSubmatch(lower); m != nil {
		phrase = m[1]
	} else if m := prewarmTopicRe.FindStringSubmatch(lower); m != nil {
		phrase = m[1]
	} else if m := regexp.MustCompile(`^add\s+(.+)$`).FindStringSubmatch(lower); m != nil {
		// Bare "add X news" (or a known topic): only treat as memory
		// when it reads like a news topic, so "add 2 and 3" stays live.
		if _, _, builtin := resolveSpokenTopic(m[1]); builtin || strings.Contains(m[1], "news") {
			phrase = m[1]
		}
	}
	if phrase != "" {
		id, label, _ := resolveSpokenTopic(phrase)
		for _, raw := range memory.Topics {
			if entryTopicID(raw) == id {
				return fmt.Sprintf("You're already pre-warming %s.", label), true
			}
		}
		raw, _ := json.Marshal(memoryTopicFor(id, label, memory.Location))
		memory.Topics = append(memory.Topics, raw)
		if err := writePrewarmMemory(s.memoryPath, memory); err != nil {
			return "Sorry, I couldn't update your pre-warm topics.", true
		}
		s.loadPrewarmMemory()
		return fmt.Sprintf("Done — I'll pre-warm %s for you in the morning.", label), true
	}

	return "", false
}
