package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeFakeMoliSearch returns a fake moli that serves ddgFixture for
// search engines and a distinct marker for fetched source pages, so
// tests can tell search results apart from fetched pages.
func writeFakeMoliSearch(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "moli")
	script := "#!/bin/sh\ncase \"$*\" in *duckduckgo*|*yahoo*) cat <<'FIXTURE'\n" + ddgFixture + "\nFIXTURE\n;; *) echo \"AUTHORITATIVE SOURCE PAGE\" ;; esac\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPrewarmWindow(t *testing.T) {
	s := NewSchedulerWithTopics(nil)
	s.prewarmHour, s.prewarmMinute = 5, 30
	if s.inPrewarmWindow(time.Date(2026, 1, 2, 5, 29, 0, 0, time.UTC)) {
		t.Error("05:29 should not be in the window")
	}
	if !s.inPrewarmWindow(time.Date(2026, 1, 2, 5, 30, 0, 0, time.UTC)) {
		t.Error("05:30 should be in the window")
	}
	if !s.inPrewarmWindow(time.Date(2026, 1, 2, 6, 59, 0, 0, time.UTC)) {
		t.Error("06:59 should be in the window")
	}
	if s.inPrewarmWindow(time.Date(2026, 1, 2, 7, 0, 0, 0, time.UTC)) {
		t.Error("07:00 should be past the window")
	}
}

func TestBriefingTaskPromptRequiresAuthoritativeWebSearch(t *testing.T) {
	prompt := briefingTaskPrompt("December 24, 2026")
	for _, want := range []string{"December 24, 2026", "web_search", "authoritative", "child", "Do not answer from memory"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("briefing task prompt missing %q: %s", want, prompt)
		}
	}
}

func TestPreferAuthoritativeResults(t *testing.T) {
	mixed := []SearchResult{
		{Title: "Blog", URL: "https://example.com/post"},
		{Title: "BBC story", URL: "https://www.bbc.com/news/story"},
		{Title: "Forecast", URL: "https://www.bom.gov.au/locations/sydney"},
		{Title: "NASA story", URL: "https://nasa.gov/news"},
	}
	got := preferAuthoritative(mixed)
	if len(got) != 3 || got[0].Title != "BBC story" || got[1].Title != "Forecast" || got[2].Title != "NASA story" {
		t.Errorf("preferAuthoritative(mixed) = %+v, want BBC/BOM/NASA only", got)
	}
	none := mixed[:1]
	if got := preferAuthoritative(none); len(got) != 1 || got[0].Title != "Blog" {
		t.Errorf("preferAuthoritative(no authoritative) = %+v, want input unchanged", got)
	}
	if isAuthoritativeURL("https://example.com/x") || isAuthoritativeURL("not a url") {
		t.Error("non-authoritative / unparseable URLs must not be authoritative")
	}
}

func TestBriefingPromptWithResultsGroundsInToolResults(t *testing.T) {
	prompt := briefingPromptWithResults("December 24, 2026", []string{"1. BBC story - something happened"})
	if !strings.Contains(prompt, "December 24, 2026") || !strings.Contains(prompt, "BBC story") ||
		!strings.Contains(prompt, "do not invent facts") || !strings.Contains(prompt, "under 120 words") {
		t.Errorf("grounded briefing prompt = %q", prompt)
	}
}

func TestFallbackBriefingPrompt(t *testing.T) {
	prompt := fallbackBriefingPrompt("December 24, 2026")
	if !strings.Contains(prompt, "science fact") || !strings.Contains(prompt, "December 24, 2026") {
		t.Errorf("fallback prompt = %q", prompt)
	}
}

func TestGenerateBriefingUsesAgentWebSearchAndPrefersAuthoritative(t *testing.T) {
	var recorded string
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"","tool_calls":[
		{"id":"1","function":{"name":"web_search","arguments":{"query":"top news today"}}}
	]},"done":true}`, &recorded)
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	server.moliBin = writeFakeMoliSearch(t)
	server.webSearchEnabled = true
	scheduler := NewScheduler()
	scheduler.generateBriefing(server)

	if got := scheduler.GetCachedBriefing(); got != "It is sunny." {
		t.Fatalf("cached briefing = %q, want streamed answer", got)
	}
	// ddgFixture's first result is AccuWeather (non-authoritative);
	// only the Bureau of Meteorology result may reach the model.
	if !strings.Contains(recorded, "Bureau of Meteorology") || !strings.Contains(recorded, "Fine and warm") ||
		!strings.Contains(recorded, "AUTHORITATIVE SOURCE PAGE") {
		t.Errorf("generate prompt missing authoritative results: %s", recorded)
	}
	if strings.Contains(recorded, "Sunny on Tuesday") {
		t.Errorf("generate prompt leaked non-authoritative AccuWeather result: %s", recorded)
	}
	if scheduler.LastBriefingAt().IsZero() {
		t.Error("LastBriefingAt should be set after generation")
	}
}

func TestGenerateBriefingSafetyNetSearchesWhenModelDeclines(t *testing.T) {
	var recorded string
	ollama := chatMock(t, `{"message":{"role":"assistant","content":""},"done":true}`, &recorded)
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	server.moliBin = writeFakeMoliSearch(t)
	server.webSearchEnabled = true
	scheduler := NewScheduler()
	scheduler.generateBriefing(server)

	if got := scheduler.GetCachedBriefing(); got != "It is sunny." {
		t.Fatalf("cached briefing = %q", got)
	}
	if !strings.Contains(recorded, "Bureau of Meteorology") || !strings.Contains(recorded, "do not invent facts") {
		t.Errorf("safety-net prompt not grounded in search results: %s", recorded)
	}
}

func TestGenerateBriefingFallsBackWhenSearchFails(t *testing.T) {
	var recorded string
	ollama := chatMock(t, `{"message":{"role":"assistant","content":""},"done":true}`, &recorded)
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	server.moliBin = writeFakeMoli(t, "", 1)
	server.webSearchEnabled = true
	scheduler := NewScheduler()
	scheduler.generateBriefing(server)

	if got := scheduler.GetCachedBriefing(); got != "It is sunny." {
		t.Fatalf("cached briefing = %q, want fallback generation", got)
	}
	if !strings.Contains(recorded, "science fact") {
		t.Errorf("expected fallback prompt when search fails: %s", recorded)
	}
}

func TestGenerateBriefingDoesNotCacheEmptyResponse(t *testing.T) {
	var mu sync.Mutex
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/chat":
			_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":""},"done":true}`))
		case "/api/generate":
			_ = json.NewEncoder(w).Encode(OllamaResponse{Done: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollama.Close()

	server := NewServer(ollama.URL, "test-model")
	server.moliBin = writeFakeMoli(t, "", 1)
	server.webSearchEnabled = true
	scheduler := NewScheduler()
	scheduler.generateBriefing(server)

	if got := scheduler.GetCachedBriefing(); got != "" {
		t.Errorf("empty generation must not be cached, got %q", got)
	}
	if !scheduler.LastBriefingAt().IsZero() {
		t.Error("LastBriefingAt should stay zero for an empty generation")
	}
}
