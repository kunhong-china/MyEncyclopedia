package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Daily briefing generation: the agent itself decides what to search
// for, web_search fetches it through the moli browser, and only then
// does the model write the briefing from those results. There are no
// configured news feeds; authoritative hosts are preferred when the
// search results include them.

var authoritativeHosts = []string{
	"abc.net.au", "abcnews.go.com", "apnews.com", "bbc.com",
	"bbc.co.uk", "cbc.ca", "dw.com", "npr.org", "reuters.com",
	"theguardian.com", "smh.com.au", "theage.com.au",
}

func isAuthoritativeURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	if host == "" {
		return false
	}
	// Government and academic domains: bom.gov.au, nasa.gov, *.edu.
	for _, label := range strings.Split(host, ".") {
		if label == "gov" || label == "edu" {
			return true
		}
	}
	for _, domain := range authoritativeHosts {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// preferAuthoritative returns only the authoritative results when at
// least one is present; otherwise it keeps every result (best effort).
func preferAuthoritative(results []SearchResult) []SearchResult {
	var kept []SearchResult
	for _, result := range results {
		if isAuthoritativeURL(result.URL) {
			kept = append(kept, result)
		}
	}
	if len(kept) > 0 {
		return kept
	}
	return results
}

func briefingTaskPrompt(date string) string {
	return "You are Project Jarvis, a helpful, child-friendly AI assistant. " +
		"Today is " + date + ". Prepare today's daily news briefing for a child. " +
		"Use the web_search tool at least twice, with different queries, and prefer authoritative sources only: " +
		"official government and science agencies (for example .gov sites, NASA, and the Bureau of Meteorology) " +
		"and reputable news outlets (for example ABC News, BBC News, Reuters, AP, and NPR). " +
		"Do not rely on social media, blogs, forums, or aggregators. " +
		"Look for 2-3 important, child-appropriate stories. Omit anything violent, scary, or graphic. " +
		"Do not answer from memory; use web_search."
}

func fallbackBriefingPrompt(date string) string {
	return "You are Project Jarvis, a helpful AI assistant. Generate a concise, child-friendly daily briefing for " +
		date + ". Include one fun science fact, a motivational quote for the day, and a brief weather reminder to check conditions. Keep it under 100 words and format it as a cheerful greeting."
}

func briefingPromptWithResults(date string, results []string) string {
	var b strings.Builder
	b.WriteString("You are Project Jarvis, a helpful, child-friendly AI assistant. ")
	b.WriteString("Write a concise, child-friendly daily news briefing for " + date + " (under 120 words, cheerful greeting). ")
	b.WriteString("Summarise 2-3 stories from the tool results below, in kid-friendly words. ")
	b.WriteString("Use only the results below; do not invent facts. Skip any story that is violent, scary, or graphic.\n\nTool results:\n")
	for i, result := range results {
		fmt.Fprintf(&b, "\n--- Result %d ---\n%s\n", i+1, result)
	}
	return b.String()
}

// briefingPrompt runs the agent phase for the briefing: the model picks
// tools, the server executes them (web_search through moli, preferring
// authoritative hosts), and the returned prompt is grounded in those
// results. grounded is false when no search results were obtained and
// the fallback prompt was returned instead.
func (s *Server) briefingPrompt(ctx context.Context, date string) (string, bool) {
	if s.webSearchEnabled {
		if calls, err := s.ollamaClient.ChatWithTools(ctx, briefingTaskPrompt(date), nil); err == nil && len(calls) > 0 {
			var results []string
			searched := false
			for _, call := range calls {
				if ctx.Err() != nil {
					return "", false
				}
				if result, ok := s.executeBriefingToolCall(ctx, call); ok && result != "" {
					results = append(results, result)
					if call.Name == "web_search" {
						searched = true
					}
				}
			}
			if searched && len(results) > 0 {
				return briefingPromptWithResults(date, results), true
			}
		}
		// Safety net: the model declined to search, so search on its
		// behalf instead of writing the briefing from memory.
		if prompt, ok := s.briefingSearchPrompt(ctx, date); ok {
			return prompt, true
		}
	}
	return fallbackBriefingPrompt(date), false
}

// briefingSearchPrompt is the forced-search fallback: it searches for
// today's top and science news, prefers authoritative results, fetches
// the top source pages, and builds a grounded briefing prompt.
func (s *Server) briefingSearchPrompt(ctx context.Context, date string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var results []SearchResult
	seen := map[string]bool{}
	for _, query := range []string{"top news today", "science news today"} {
		found, err := s.searchWeb(ctx, query)
		if err != nil {
			continue
		}
		for _, result := range preferAuthoritative(found) {
			if seen[result.URL] || seen[result.Title] {
				continue
			}
			seen[result.URL] = true
			seen[result.Title] = true
			results = append(results, result)
			if len(results) >= 5 {
				break
			}
		}
		if len(results) >= 5 {
			break
		}
	}
	if len(results) == 0 {
		return "", false
	}
	return briefingPromptWithResults(date, []string{s.formatSearchResults(ctx, results)}), true
}

func (s *Server) executeBriefingToolCall(ctx context.Context, call ToolCall) (string, bool) {
	switch call.Name {
	case "web_search":
		query := strings.TrimSpace(call.Arguments["query"])
		if query == "" || !s.webSearchEnabled {
			return "", false
		}
		results, err := s.searchWeb(ctx, query)
		if err != nil {
			return "", false
		}
		return s.formatSearchResults(ctx, preferAuthoritative(results)), true
	case "wikipedia":
		topic := strings.TrimSpace(call.Arguments["topic"])
		if topic == "" || s.wikiBase == "" {
			return "", false
		}
		return fetchWikipediaSummary(s.httpClient, s.wikiBase, topic)
	}
	return "", false
}

// formatSearchResults renders search results plus the top fetched
// source pages, so the model sees the actual article text, not just
// snippets. Shared by the interactive agent and the briefing.
func (s *Server) formatSearchResults(ctx context.Context, results []SearchResult) string {
	var b strings.Builder
	for i, result := range results {
		fmt.Fprintf(&b, "%d. %s - %s (%s)\n", i+1, result.Title, result.Snippet, result.URL)
	}
	if pages := s.fetchTopSources(ctx, results); len(pages) > 0 {
		b.WriteString("\nSource pages:\n")
		for i, page := range pages {
			fmt.Fprintf(&b, "\n--- Source %d ---\n%s\n", i+1, page)
		}
	}
	return b.String()
}
