package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePrewarmMemoryStringsAndObjects(t *testing.T) {
	data := []byte(`{"version":1,"prewarm_time":"06:00","location":"Sydney",
		"topics":["world","NBA","financial news","local",
			{"id":"football","label":"football","keywords":["afl"],"search_query":"AFL news today"}]}`)
	topics, hour, minute, err := parsePrewarmMemory(data)
	if err != nil {
		t.Fatal(err)
	}
	if hour != 6 || minute != 0 || len(topics) != 5 {
		t.Fatalf("parse = %d topics at %02d:%02d, want 5 at 06:00", len(topics), hour, minute)
	}
	byID := map[string]NewsTopic{}
	for _, topic := range topics {
		byID[topic.ID] = topic
	}
	if !containsString(byID["nba"].Keywords, "basketball") {
		t.Errorf("NBA shorthand should use built-in keywords: %+v", byID["nba"])
	}
	if byID["financial-news"].Label != "financial news" || byID["financial-news"].SearchQuery != "financial news today" {
		t.Errorf("financial shorthand = %+v", byID["financial-news"])
	}
	if !strings.Contains(byID["local"].SearchQuery, "Sydney") || !containsString(byID["local"].Keywords, "sydney news") {
		t.Errorf("local should use location: %+v", byID["local"])
	}
	if byID["football"].Label != "football news" || byID["football"].SearchQuery != "AFL news today" || len(byID["football"].Keywords) != 1 {
		t.Errorf("football object override = %+v", byID["football"])
	}
}

func TestParsePrewarmMemoryDefaultsAndErrors(t *testing.T) {
	topics, hour, minute, err := parsePrewarmMemory([]byte(`{"topics":["world"]}`))
	if err != nil || hour != 5 || minute != 30 || len(topics) != 1 {
		t.Fatalf("empty prewarm_time should default to 05:30, got %d:%02d %v %v", hour, minute, topics, err)
	}
	if _, _, _, err := parsePrewarmMemory([]byte(`{"prewarm_time":"5pm","topics":["world"]}`)); err == nil {
		t.Error("invalid prewarm_time should error")
	}
	if _, _, _, err := parsePrewarmMemory([]byte(`{"topics":[]}`)); err == nil {
		t.Error("no topics should error")
	}
	if _, _, _, err := parsePrewarmMemory([]byte(`not json`)); err == nil {
		t.Error("invalid JSON should error")
	}
}

func TestLoadPrewarmMemorySeedsMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory", "prewarm.json")
	topics, hour, _, err := loadPrewarmMemoryFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if hour != 5 || len(topics) != len(defaultNewsTopicIDs) {
		t.Fatalf("seeded memory = %d topics at hour %d, want %d at 05", len(topics), hour, len(defaultNewsTopicIDs))
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("seed file not written: %v", err)
	}
	// Edit the file, then reload: the new content must win.
	if err := os.WriteFile(path, []byte(`{"prewarm_time":"05:45","topics":["nba","china"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	topics, hour, minute, err := loadPrewarmMemoryFile(path)
	if err != nil || hour != 5 || minute != 45 || len(topics) != 2 || topics[0].ID != "nba" {
		t.Fatalf("reload after edit = %+v at %02d:%02d err=%v", topics, hour, minute, err)
	}
}

func TestSchedulerLoadPrewarmMemoryKeepsPreviousOnBadFile(t *testing.T) {
	s := NewSchedulerWithTopics(allNewsTopics[:1])
	s.memoryPath = filepath.Join(t.TempDir(), "prewarm.json")
	if err := os.WriteFile(s.memoryPath, []byte(`{broken`), 0o644); err != nil {
		t.Fatal(err)
	}
	s.loadPrewarmMemory()
	if len(s.topics) != 1 || s.topics[0].ID != "world" {
		t.Errorf("bad memory file should keep previous topics, got %+v", s.topics)
	}
	s.memoryPath = filepath.Join(t.TempDir(), "prewarm.json")
	s.loadPrewarmMemory() // missing file -> seed
	if len(s.topics) != len(defaultNewsTopicIDs) {
		t.Errorf("seeded scheduler topics = %d, want %d", len(s.topics), len(defaultNewsTopicIDs))
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
