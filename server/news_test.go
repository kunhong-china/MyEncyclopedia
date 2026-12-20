package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const rssSample = `<?xml version="1.0"?><rss version="2.0"><channel><title>Test Feed</title>
<item><title>Robots learn to dance</title><link>https://example.com/1</link><description><p>Robots &amp; humans danced.</p></description></item>
<item><title></title><link>https://example.com/skip</link></item>
<item><title>New comet spotted</title><link>https://example.com/2</link><description>A comet!</description></item>
</channel></rss>`

const atomSample = `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom">
<entry><title>Atom Headline</title><link href="https://example.com/atom"/><summary>Atom summary</summary></entry></feed>`

func TestParseRSSFeed(t *testing.T) {
	items, err := parseRSSFeed([]byte(rssSample), "example.com")
	if err != nil || len(items) != 2 {
		t.Fatalf("parseRSSFeed = %v, %v; want 2 items", items, err)
	}
	if items[0].Title != "Robots learn to dance" || items[0].Description != "Robots & humans danced." {
		t.Errorf("first item = %+v", items[0])
	}
}

func TestParseAtomFeedAndInvalid(t *testing.T) {
	items, err := parseRSSFeed([]byte(atomSample), "example.com")
	if err != nil || len(items) != 1 || items[0].Title != "Atom Headline" {
		t.Fatalf("atom parse = %v, %v", items, err)
	}
	if _, err := parseRSSFeed([]byte("not xml at all"), "x"); err == nil {
		t.Error("invalid feed should error")
	}
}

func TestFetchNewsSkipsDeadFeedAndDedupes(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(rssSample))
	}))
	defer good.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer dead.Close()

	items, err := FetchNews(good.Client(), []string{dead.URL, good.URL, good.URL}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Title != "Robots learn to dance" {
		t.Fatalf("FetchNews = %+v, want 2 deduped items from good feed", items)
	}
	if _, err := FetchNews(good.Client(), []string{dead.URL}, 5); err == nil {
		t.Error("all feeds failing should error")
	}
	if items, err := FetchNews(good.Client(), nil, 5); err != nil || len(items) != 0 {
		t.Errorf("no feeds = %v, %v; want empty, nil", items, err)
	}
}

func TestFormatBriefingPrompt(t *testing.T) {
	withNews := formatBriefingPrompt("January 2, 2006", []NewsItem{{Title: "Robots learn to dance"}})
	if !strings.Contains(withNews, "Robots learn to dance") || !strings.Contains(withNews, "do not invent") {
		t.Errorf("prompt with news = %q", withNews)
	}
	without := formatBriefingPrompt("January 2, 2006", nil)
	if !strings.Contains(without, "science fact") {
		t.Errorf("fallback prompt = %q", without)
	}
}

func TestIsBriefingTime(t *testing.T) {
	if !isBriefingTime(time.Date(2026, 1, 2, 6, 0, 30, 0, time.UTC)) {
		t.Error("06:00 should trigger")
	}
	if isBriefingTime(time.Date(2026, 1, 2, 6, 1, 0, 0, time.UTC)) {
		t.Error("06:01 should not trigger")
	}
}

func TestGenerateBriefingUsesNewsHeadlines(t *testing.T) {
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(rssSample))
	}))
	defer feed.Close()
	var capturedPrompt string
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req OllamaRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		capturedPrompt = req.Prompt
		_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "Good morning! ", Done: false})
		_ = json.NewEncoder(w).Encode(OllamaResponse{Response: "Here is the news.", Done: true})
	}))
	defer ollama.Close()

	scheduler := NewSchedulerWithFeeds([]string{feed.URL}, feed.Client())
	scheduler.generateBriefing(NewOllamaClient(ollama.URL, "test-model"))
	if got := scheduler.GetCachedBriefing(); got != "Good morning! Here is the news." {
		t.Fatalf("cached briefing = %q", got)
	}
	if !strings.Contains(capturedPrompt, "Robots learn to dance") {
		t.Errorf("Ollama prompt did not include headline: %q", capturedPrompt)
	}
	if scheduler.LastBriefingAt().IsZero() {
		t.Error("LastBriefingAt should be set after generation")
	}
}
