package main

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Web search is a tool the agent loop uses before answering questions
// that depend on the current world (weather, news, "search for ...").
// It shells out to the moli headless browser, exactly like the agent
// does for web research, and feeds the results to the LLM as context
// instead of letting the model answer from training data.

type SearchResult struct {
	Title   string
	Snippet string
	URL     string
}

var webSearchEngines = []string{
	"https://html.duckduckgo.com/html/?q=%s",
	"https://search.yahoo.com/search?p=%s",
}

var (
	weatherKeywords = []string{
		"weather", "forecast", "temperature", "raining", "rain today",
		"will it rain", "sunny", "windy", "humid", "precipitation",
	}
	searchKeywords = []string{
		"search for", "search the web", "look up", "google",
		"news", "latest", "find out", "check online", "browse the web",
	}
	locationRe     = regexp.MustCompile(`(?i)\b(?:in|for|near|at)\s+([A-Z][a-z]+(?:\s+[A-Z][a-z]+)?)`)
	markdownLinkRe = regexp.MustCompile(`\[([^\]]+)\]\((https?://[^)\s]+)\)`)
)

func detectWebSearchIntent(prompt string) bool {
	lower := strings.ToLower(prompt)
	for _, kw := range append(append([]string{}, weatherKeywords...), searchKeywords...) {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isWeatherPrompt(prompt string) bool {
	lower := strings.ToLower(prompt)
	for _, kw := range weatherKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func extractLocation(prompt string) string {
	m := locationRe.FindStringSubmatch(prompt)
	if m == nil {
		return ""
	}
	place := strings.TrimSpace(m[1])
	// Avoid treating time phrases ("in the next two days") as places.
	first := strings.ToLower(strings.Fields(place)[0])
	if first == "the" || first == "next" || first == "this" || first == "a" ||
		first == "an" || first == "two" || first == "tomorrow" || first == "today" {
		return ""
	}
	return place
}

func buildSearchQuery(prompt, location string) string {
	if isWeatherPrompt(prompt) {
		// Search engines return junk for raw questions like "What's the
		// weather like in the next 2 days?"; a cleaned query ("weather
		// forecast next 2 days") returns real forecast results.
		timeframe := "next 2 days"
		switch lower := strings.ToLower(prompt); {
		case strings.Contains(lower, "tomorrow"):
			timeframe = "tomorrow"
		case strings.Contains(lower, "today"):
			timeframe = "today"
		case strings.Contains(lower, "week"):
			timeframe = "this week"
		}
		if location != "" {
			return "weather forecast " + location + " " + timeframe
		}
		return "weather forecast " + timeframe
	}
	return prompt
}

func unwrapSearchURL(rawURL string) string {
	if strings.Contains(rawURL, "duckduckgo.com/l/") {
		if parsed, err := url.Parse(rawURL); err == nil {
			if target := parsed.Query().Get("uddg"); target != "" {
				return target
			}
		}
	}
	return rawURL
}

func cleanSnippet(line string) string {
	if m := markdownLinkRe.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(strings.ReplaceAll(m[1], "**", ""))
	}
	return strings.TrimSpace(strings.ReplaceAll(line, "**", ""))
}

func extractSearchResults(markdown string, max int) []SearchResult {
	var results []SearchResult
	seen := map[string]bool{}
	lines := strings.Split(markdown, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "## [") && !strings.HasPrefix(trimmed, "### [") &&
			!strings.HasPrefix(trimmed, "- [") && !strings.HasPrefix(trimmed, "* [") {
			continue
		}
		m := markdownLinkRe.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		title := strings.TrimSpace(strings.ReplaceAll(m[1], "**", ""))
		rawURL := unwrapSearchURL(m[2])
		if strings.Contains(rawURL, "search.yahoo.com") || strings.Contains(rawURL, "search.brave.com") ||
			strings.Contains(rawURL, "duckduckgo.com/html") || title == "" {
			continue
		}
		if seen[title] || seen[rawURL] {
			continue
		}
		seen[title] = true
		seen[rawURL] = true
		snippet := ""
		for j := i + 1; j < len(lines) && j <= i+4; j++ {
			candidate := strings.TrimSpace(lines[j])
			if candidate == "" || strings.HasPrefix(candidate, "#") ||
				strings.HasPrefix(candidate, "- [") || strings.HasPrefix(candidate, "* [") ||
				strings.HasPrefix(candidate, "[![") {
				continue
			}
			snippet = html.UnescapeString(cleanSnippet(candidate))
			break
		}
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		results = append(results, SearchResult{Title: title, Snippet: snippet, URL: rawURL})
		if max > 0 && len(results) >= max {
			break
		}
	}
	return results
}

func runMoliSearch(ctx context.Context, moliBin, searchURL string) (string, error) {
	cmd := exec.CommandContext(ctx, moliBin, "fetch", "--timeout-ms", "10000",
		"--wait", "done", "--dump", "markdown", searchURL)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	if len(out) > 64<<10 {
		out = out[:64<<10]
	}
	return string(out), nil
}

func (s *Server) searchWeb(ctx context.Context, query string) ([]SearchResult, error) {
	var mu sync.Mutex
	var all []SearchResult
	seen := map[string]bool{}
	var wg sync.WaitGroup
	failures := 0
	for _, engine := range webSearchEngines {
		wg.Add(1)
		go func(engineURL string) {
			defer wg.Done()
			markdown, err := runMoliSearch(ctx, s.moliBin, fmt.Sprintf(engineURL, url.QueryEscape(query)))
			if err != nil {
				mu.Lock()
				failures++
				mu.Unlock()
				return
			}
			for _, result := range extractSearchResults(markdown, 5) {
				mu.Lock()
				if !seen[result.Title] {
					seen[result.Title] = true
					all = append(all, result)
				}
				mu.Unlock()
				if len(all) >= 5 {
					return
				}
			}
		}(engine)
	}
	wg.Wait()
	if len(all) == 0 {
		return nil, fmt.Errorf("no search results (failures: %d)", failures)
	}
	return all, nil
}

func fetchSearchSource(ctx context.Context, moliBin, pageURL string) (string, error) {
	cmd := exec.CommandContext(ctx, moliBin, "fetch", "--timeout-ms", "10000",
		"--wait", "done", "--dump", "markdown", pageURL)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	if len(out) > 32<<10 {
		out = out[:32<<10]
	}
	return string(out), nil
}

// fetchTopSources fetches up to two result pages in parallel. Search
// snippets alone rarely contain the actual data (e.g. temperatures),
// so the LLM needs the source pages themselves.
func (s *Server) fetchTopSources(ctx context.Context, results []SearchResult) []string {
	var mu sync.Mutex
	var pages []string
	var wg sync.WaitGroup
	for i, result := range results {
		if i >= 2 {
			break
		}
		wg.Add(1)
		go func(pageURL string) {
			defer wg.Done()
			markdown, err := fetchSearchSource(ctx, s.moliBin, pageURL)
			if err == nil && strings.TrimSpace(markdown) != "" {
				markdown = trimPageMarkdown(markdown, 12000)
				mu.Lock()
				pages = append(pages, markdown)
				mu.Unlock()
			}
		}(result.URL)
	}
	wg.Wait()
	return pages
}

// trimPageMarkdown drops leading navigation boilerplate by starting
// at the first H1 heading, then caps the page. A flat cut from the
// top loses the actual content: the forecast text sits ~13 KB into
// the Bureau of Meteorology page, behind its nav menus.
func trimPageMarkdown(markdown string, max int) string {
	if idx := strings.Index(markdown, "\n# "); idx >= 0 {
		markdown = markdown[idx+1:]
	}
	if len(markdown) > max {
		markdown = markdown[:max]
	}
	return markdown
}

// webSearchPrompt returns an LLM prompt augmented with fresh search
// results, or ("", false) when the prompt should go to the LLM as-is.
func (s *Server) webSearchPrompt(ctx context.Context, prompt string) (string, bool) {
	if !s.webSearchEnabled || !detectWebSearchIntent(prompt) {
		return "", false
	}
	location := s.webSearchLocation
	if location == "" {
		location = extractLocation(prompt)
	}
	query := buildSearchQuery(prompt, location)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	results, err := s.searchWeb(ctx, query)
	if err != nil {
		return "", false
	}
	var b strings.Builder
	b.WriteString("You are Project Jarvis, a helpful, child-friendly AI assistant. ")
	b.WriteString("Answer the user's question using ONLY the web search results below. ")
	b.WriteString("Do not invent facts that are not in the results. Keep the answer under 120 words. Reply in the same language as the user's question.\n\n")
	b.WriteString("User question: " + prompt + "\n\nWeb search results:\n")
	for i, result := range results {
		fmt.Fprintf(&b, "%d. %s - %s (%s)\n", i+1, result.Title, result.Snippet, result.URL)
	}
	if pages := s.fetchTopSources(ctx, results); len(pages) > 0 {
		b.WriteString("\nSource pages:\n")
		for i, page := range pages {
			fmt.Fprintf(&b, "\n--- Source %d ---\n%s\n", i+1, page)
		}
	}
	return b.String(), true
}
