package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Pre-warm memory: a user-editable JSON file (default
// memory/prewarm.json, next to the server binary's working directory)
// recording what the morning pre-warm should research. The scheduler
// loads it at startup and again before each daily run, so editing it
// takes effect without recompiling; NEWS_TOPICS is only a fallback
// when the file cannot be loaded.
//
// Topics may be written as shorthand strings ("nba", "financial
// news", "local") or as full objects overriding the built-in
// defaults:
//
//	{"id": "football", "label": "football", "keywords": ["afl"],
//	 "search_query": "AFL news today"}

type memoryTopic struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Keywords    []string `json:"keywords"`
	SearchQuery string   `json:"search_query"`
}

type prewarmMemory struct {
	Version     int               `json:"version"`
	PrewarmTime string            `json:"prewarm_time"`
	Location    string            `json:"location"`
	Topics      []json.RawMessage `json:"topics"`
}

func defaultPrewarmMemory() prewarmMemory {
	memory := prewarmMemory{Version: 1, PrewarmTime: "05:30"}
	for _, topic := range allNewsTopics {
		raw, _ := json.Marshal(memoryTopic{
			ID: topic.ID, Label: topic.Label,
			Keywords: topic.Keywords, SearchQuery: topic.SearchQuery,
		})
		memory.Topics = append(memory.Topics, raw)
	}
	return memory
}

func seedPrewarmMemory(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(defaultPrewarmMemory(), "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func slugify(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func builtinTopic(id string) (NewsTopic, bool) {
	for _, topic := range allNewsTopics {
		if topic.ID == id {
			return topic, true
		}
	}
	return NewsTopic{}, false
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[strings.ToLower(value)] {
			seen[strings.ToLower(value)] = true
			out = append(out, value)
		}
	}
	return out
}

func derivedKeywords(label string) []string {
	keywords := []string{strings.ToLower(label)}
	for _, word := range strings.Fields(label) {
		keywords = append(keywords, strings.ToLower(word))
	}
	return uniqueStrings(keywords)
}

func normalizeTopicString(raw, location string) (NewsTopic, bool) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return NewsTopic{}, false
	}
	if topic, ok := builtinTopic(strings.ToLower(name)); ok {
		return applyLocalLocation(topic, location), true
	}
	label := name
	if !strings.HasSuffix(strings.ToLower(label), "news") {
		label += " news"
	}
	return NewsTopic{
		ID:          slugify(name),
		Label:       label,
		Keywords:    derivedKeywords(label),
		SearchQuery: strings.ToLower(label) + " today",
	}, true
}

func normalizeTopicObject(obj memoryTopic, location string) (NewsTopic, bool) {
	id := slugify(obj.ID)
	if id == "" {
		id = slugify(obj.Label)
	}
	if id == "" {
		return NewsTopic{}, false
	}
	builtin, hasBuiltin := builtinTopic(id)
	label := strings.TrimSpace(obj.Label)
	if label == "" {
		if hasBuiltin {
			label = builtin.Label
		} else {
			label = id
			if !strings.HasSuffix(label, "news") {
				label += " news"
			}
		}
	} else if !strings.HasSuffix(strings.ToLower(label), "news") && !hasBuiltin {
		label += " news"
	}
	keywords := obj.Keywords
	if len(keywords) == 0 && hasBuiltin {
		keywords = builtin.Keywords
	}
	if len(keywords) == 0 {
		keywords = derivedKeywords(label)
	}
	query := strings.TrimSpace(obj.SearchQuery)
	if query == "" {
		if hasBuiltin {
			query = builtin.SearchQuery
		} else {
			query = strings.ToLower(label) + " today"
		}
	}
	return applyLocalLocation(NewsTopic{
		ID: id, Label: label,
		Keywords: uniqueStrings(keywords), SearchQuery: query,
	}, location), true
}

func applyLocalLocation(topic NewsTopic, location string) NewsTopic {
	if topic.ID != "local" || strings.TrimSpace(location) == "" {
		return topic
	}
	if topic.SearchQuery == "local news today" {
		topic.SearchQuery = "local news today " + strings.TrimSpace(location)
	}
	topic.Keywords = uniqueStrings(append(topic.Keywords,
		strings.ToLower(strings.TrimSpace(location))+" news",
		strings.ToLower(strings.TrimSpace(location))))
	return topic
}

// parsePrewarmMemory normalizes a memory file into topics and a
// pre-warm time. Empty prewarm_time defaults to 05:30; an invalid
// time or no valid topics is an error so callers keep their previous
// configuration instead of silently pre-warming nothing.
func parsePrewarmMemory(data []byte) ([]NewsTopic, int, int, error) {
	var memory prewarmMemory
	if err := json.Unmarshal(data, &memory); err != nil {
		return nil, 0, 0, fmt.Errorf("parsing pre-warm memory: %w", err)
	}
	hour, minute := 5, 30
	if strings.TrimSpace(memory.PrewarmTime) != "" {
		parsed, err := time.Parse("15:04", strings.TrimSpace(memory.PrewarmTime))
		if err != nil {
			return nil, 0, 0, fmt.Errorf("invalid prewarm_time %q: want HH:MM", memory.PrewarmTime)
		}
		hour, minute = parsed.Hour(), parsed.Minute()
	}
	var topics []NewsTopic
	seen := map[string]bool{}
	for _, raw := range memory.Topics {
		var topic NewsTopic
		var ok bool
		var name string
		if json.Unmarshal(raw, &name) == nil {
			topic, ok = normalizeTopicString(name, memory.Location)
		} else {
			var obj memoryTopic
			if err := json.Unmarshal(raw, &obj); err != nil {
				continue
			}
			topic, ok = normalizeTopicObject(obj, memory.Location)
		}
		if ok && !seen[topic.ID] {
			seen[topic.ID] = true
			topics = append(topics, topic)
		}
	}
	if len(topics) == 0 {
		return nil, 0, 0, fmt.Errorf("pre-warm memory has no valid topics")
	}
	return topics, hour, minute, nil
}

func loadPrewarmMemoryFile(path string) ([]NewsTopic, int, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, 0, 0, err
		}
		if seedErr := seedPrewarmMemory(path); seedErr != nil {
			return nil, 0, 0, fmt.Errorf("seeding pre-warm memory: %w", seedErr)
		}
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, 0, 0, err
		}
	}
	return parsePrewarmMemory(data)
}

// loadPrewarmMemory reloads the memory file into the scheduler.
// On any error the previous topics/time are kept and the error is
// only logged, so a half-edited file never breaks the morning run.
func (s *Scheduler) loadPrewarmMemory() {
	topics, hour, minute, err := loadPrewarmMemoryFile(s.memoryPath)
	if err != nil {
		log.Printf("pre-warm memory %s: %v (keeping previous topics)", s.memoryPath, err)
		return
	}
	s.mu.Lock()
	s.topics = topics
	s.prewarmHour, s.prewarmMinute = hour, minute
	s.fromMemory = true
	s.mu.Unlock()
	log.Printf("pre-warm memory loaded: %d topics at %02d:%02d", len(topics), hour, minute)
}
