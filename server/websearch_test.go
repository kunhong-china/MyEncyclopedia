package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDetectWebSearchIntent(t *testing.T) {
	for _, prompt := range []string{
		"What's the weather like in the next 2 days?",
		"Will it rain tomorrow?",
		"Search for the latest news about space",
		"What's the news today?",
		"Look up the population of Sydney",
		"Tell me the latest NBN news.",
		"Any news about the budget?",
	} {
		if !detectWebSearchIntent(prompt) {
			t.Errorf("expected web search intent for %q", prompt)
		}
	}
	for _, prompt := range []string{"Tell me a joke", "What is 2 + 2?", "Who wrote Hamlet?", ""} {
		if detectWebSearchIntent(prompt) {
			t.Errorf("expected no web search intent for %q", prompt)
		}
	}
}

func TestExtractLocationAndQuery(t *testing.T) {
	if got := extractLocation("What's the weather like in Sydney?"); got != "Sydney" {
		t.Errorf("location = %q, want Sydney", got)
	}
	if got := extractLocation("What's the weather like in the next two days?"); got != "" {
		t.Errorf("time phrase should not be a location, got %q", got)
	}
	if got := buildSearchQuery("What's the weather like in the next 2 days?", "Sydney"); got != "weather forecast Sydney next 2 days" {
		t.Errorf("query = %q", got)
	}
	if got := buildSearchQuery("What's the weather in Sydney?", "Sydney"); got != "weather forecast Sydney next 2 days" {
		t.Errorf("query = %q", got)
	}
	if got := buildSearchQuery("What's the weather like in the next 2 days?", ""); got != "weather forecast next 2 days" {
		t.Errorf("query = %q", got)
	}
}

const ddgFixture = `weather forecast Sydney next 2 days

## [Sydney, New South Wales, Australia 10-Day Weather | AccuWeather](https://duckduckgo.com/l/?uddg=https%3A%2F%2Fwww.accuweather.com%2Fen%2Fau%2Fsydney%2F22889%2F10%2Dday%2Dweather%2Dforecast%2F22889&rut=abc)
Sunny on Tuesday with a top of 26 degrees, partly cloudy on Wednesday.

## [Sydney Weather Forecast - Bureau of Meteorology](https://www.bom.gov.au/locations/australia/new-south-wales/metropolitan/bnsw_pt131-sydney)
Fine and warm. Maximum 27 degrees. Winds light.

## [Duplicate](https://www.accuweather.com/en/au/sydney/22889/10-day-weather-forecast/22889)
Same place again.`

func TestExtractSearchResults(t *testing.T) {
	results := extractSearchResults(ddgFixture, 5)
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2 (duplicate title deduped): %+v", len(results), results)
	}
	if results[0].Title != "Sydney, New South Wales, Australia 10-Day Weather | AccuWeather" ||
		results[0].Snippet != "Sunny on Tuesday with a top of 26 degrees, partly cloudy on Wednesday." {
		t.Errorf("first result = %+v", results[0])
	}
}

func writeFakeMoli(t *testing.T, body string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "moli")
	script := "#!/bin/sh\n"
	if body != "" {
		script += "cat <<'FIXTURE'\n" + body + "\nFIXTURE\n"
	}
	if exitCode != 0 {
		script += "exit " + strconv.Itoa(exitCode) + "\n"
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWebSearchPromptAugmentsWithResults(t *testing.T) {
	server := NewServer("http://127.0.0.1:1", "test")
	server.moliBin = writeFakeMoli(t, ddgFixture, 0)
	server.webSearchEnabled = true
	got, ok := server.webSearchPrompt(context.Background(), "What's the weather like in the next 2 days?")
	if !ok {
		t.Fatal("expected web search to be used")
	}
	if !strings.Contains(got, "Sunny on Tuesday") || !strings.Contains(got, "What's the weather like in the next 2 days?") {
		t.Errorf("augmented prompt missing results/question: %s", got)
	}
}

func TestWebSearchPromptFallsBack(t *testing.T) {
	server := NewServer("http://127.0.0.1:1", "test")
	server.moliBin = writeFakeMoli(t, "", 1)
	server.webSearchEnabled = true
	if _, ok := server.webSearchPrompt(context.Background(), "What's the weather like?"); ok {
		t.Error("failing moli should fall back to the LLM as-is")
	}
	server.moliBin = writeFakeMoli(t, ddgFixture, 0)
	server.webSearchEnabled = false
	if _, ok := server.webSearchPrompt(context.Background(), "What's the weather like?"); ok {
		t.Error("disabled web search should fall back")
	}
	if _, ok := server.webSearchPrompt(context.Background(), "Tell me a joke"); ok {
		t.Error("non-search prompt should fall back")
	}
}

func TestExtractSearchResultsUnwrapsDDGAndYahooHeadings(t *testing.T) {
	md := "### [Sydney Weather - Yahoo](https://example.com/sydney)\nWarm and sunny, 28C.\n"
	results := extractSearchResults(md, 5)
	if len(results) != 1 || results[0].URL != "https://example.com/sydney" || results[0].Snippet != "Warm and sunny, 28C." {
		t.Fatalf("results = %+v", results)
	}
	// The DDG fixture above now uses a redirect URL; it must be unwrapped.
	results = extractSearchResults(ddgFixture, 5)
	if len(results) != 2 || !strings.Contains(results[0].URL, "accuweather.com") {
		t.Fatalf("unwrapped results = %+v", results)
	}
}

func TestWebSearchPromptFetchesTopSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "moli")
	script := "#!/bin/sh\ncase \"$*\" in *duckduckgo*|*yahoo*) cat <<'FIXTURE'\n" + ddgFixture + "\nFIXTURE\n;; *) echo \"SOURCE PAGE 28 degrees and sunny\" ;; esac\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	server := NewServer("http://127.0.0.1:1", "test")
	server.moliBin = path
	server.webSearchEnabled = true
	got, ok := server.webSearchPrompt(context.Background(), "What's the weather like in the next 2 days?")
	if !ok || !strings.Contains(got, "Source pages:") || !strings.Contains(got, "SOURCE PAGE 28 degrees") {
		t.Fatalf("augmented prompt missing fetched source pages: ok=%v got=%s", ok, got)
	}
}

func TestTrimPageMarkdownDropsNavBeforeH1(t *testing.T) {
	nav := strings.Repeat("[nav link](https://example.com)\n", 200)
	page := nav + "# Eastwood Forecast\n\nPartly cloudy. High 26 degrees.\n"
	got := trimPageMarkdown(page, 12000)
	if !strings.HasPrefix(got, "# Eastwood Forecast") {
		t.Errorf("trimmed page starts with %q, want H1 heading", got[:40])
	}
	if !strings.Contains(got, "Partly cloudy. High 26 degrees.") {
		t.Errorf("trimmed page lost forecast content: %q", got)
	}
}

func TestTrimPageMarkdownCapsWithoutHeading(t *testing.T) {
	got := trimPageMarkdown(strings.Repeat("x", 20000), 100)
	if len(got) != 100 {
		t.Errorf("len = %d, want 100", len(got))
	}
}
