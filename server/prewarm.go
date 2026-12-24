package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Morning pre-warm: before 07:00 the agent researches a set of news
// topics through moli and caches finished answers, so a morning
// prompt like "NBA news?" is served from cache with no live search
// or model round-trip. Cache entries are only valid for the day
// they were generated; misses fall through to the live agent.

type NewsTopic struct {
	ID          string
	Label       string
	Keywords    []string
	SearchQuery string
}

var allNewsTopics = []NewsTopic{
	{ID: "world", Label: "world news", Keywords: []string{"world news", "international news", "global news", "news from around the world", "world"}, SearchQuery: "world news today"},
	{ID: "china", Label: "China news", Keywords: []string{"china news", "chinese news", "news from china", "china", "chinese"}, SearchQuery: "China news today"},
	{ID: "australia", Label: "Australia news", Keywords: []string{"australia news", "australian news", "news from australia", "australia", "australian"}, SearchQuery: "Australia news today"},
	{ID: "nba", Label: "NBA news", Keywords: []string{"nba", "basketball"}, SearchQuery: "NBA news today"},
	{ID: "tech", Label: "technology news", Keywords: []string{"tech news", "technology news", "tech"}, SearchQuery: "technology news today"},
	{ID: "science", Label: "science news", Keywords: []string{"science news", "science"}, SearchQuery: "science news today"},
	{ID: "financial", Label: "financial news", Keywords: []string{"financial news", "stock market", "share market", "markets", "finance"}, SearchQuery: "stock market financial news today"},
	{ID: "local", Label: "local news", Keywords: []string{"local news", "news near me", "local"}, SearchQuery: "local news today"},
}

var defaultNewsTopicIDs = []string{"world", "china", "australia", "nba", "tech", "science", "financial", "local"}

// selectNewsTopics picks topics by comma-separated ID (NEWS_TOPICS),
// preserving order and de-duplicating. Empty or all-unknown input
// falls back to the default set.
func selectNewsTopics(value string) []NewsTopic {
	byID := map[string]NewsTopic{}
	for _, topic := range allNewsTopics {
		byID[topic.ID] = topic
	}
	var picked []NewsTopic
	seen := map[string]bool{}
	for _, part := range strings.Split(value, ",") {
		id := strings.ToLower(strings.TrimSpace(part))
		if topic, ok := byID[id]; ok && !seen[id] {
			seen[id] = true
			picked = append(picked, topic)
		}
	}
	if len(picked) == 0 {
		for _, id := range defaultNewsTopicIDs {
			picked = append(picked, byID[id])
		}
	}
	return picked
}

type cachedAnswer struct {
	Text string
	At   time.Time
	Date string // local YYYY-MM-DD of generation; cache is day-scoped
}

func topicTaskPrompt(topic NewsTopic, date string) string {
	return "You are Project Jarvis, a helpful, child-friendly AI assistant. " +
		"Today is " + date + ". Prepare the latest " + topic.Label + " for a child. " +
		"Use the web_search tool to find current stories, and prefer authoritative sources only: " +
		"official government and science agencies (for example .gov sites) and reputable news outlets " +
		"(for example ABC News, BBC News, Reuters, AP, and NPR). " +
		"Do not rely on social media, blogs, forums, or aggregators. " +
		"Look for 2-3 important, child-appropriate stories. Omit anything violent, scary, or graphic. " +
		"Do not answer from memory; use web_search."
}

func topicPromptWithResults(topic NewsTopic, date string, results []string) string {
	var b strings.Builder
	b.WriteString("You are Project Jarvis, a helpful, child-friendly AI assistant. ")
	b.WriteString("Write a concise, child-friendly update on " + topic.Label + " for " + date + " (under 120 words). ")
	b.WriteString("Summarise 2-3 stories from the tool results below, in kid-friendly words. ")
	b.WriteString("Use only the results below; do not invent facts. Skip any story that is violent, scary, or graphic.\n\nTool results:\n")
	for i, result := range results {
		fmt.Fprintf(&b, "\n--- Result %d ---\n%s\n", i+1, result)
	}
	return b.String()
}

// topicPrompt runs the agent phase for one topic and returns a
// prompt grounded in web search results, or grounded=false when no
// search results were obtained.
func (s *Server) topicPrompt(ctx context.Context, topic NewsTopic, date string) (string, bool) {
	if !s.webSearchEnabled {
		return "", false
	}
	if calls, err := s.ollamaClient.ChatWithTools(ctx, topicTaskPrompt(topic, date), nil); err == nil && len(calls) > 0 {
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
			return topicPromptWithResults(topic, date, results), true
		}
	}
	// Safety net: the model declined to search, so search on its behalf.
	if results, err := s.searchWeb(ctx, topic.SearchQuery); err == nil && len(results) > 0 {
		return topicPromptWithResults(topic, date, []string{s.formatSearchResults(ctx, preferAuthoritative(results))}), true
	}
	return "", false
}

// matchTopic returns the topic whose longest keyword appears in the
// prompt, or nil. A bare topic word only counts for short prompts or
// prompts that also ask for news/today/latest, so encyclopaedia
// questions about a place are not mistaken for news requests.
func (s *Scheduler) matchTopic(prompt string) *NewsTopic {
	lower := strings.ToLower(prompt)
	var best *NewsTopic
	bestLen := 0
	for i := range s.topics {
		for _, keyword := range s.topics[i].Keywords {
			if !strings.Contains(lower, keyword) || len(keyword) <= bestLen {
				continue
			}
			if !strings.Contains(keyword, "news") && !strings.Contains(lower, "news") &&
				!strings.Contains(lower, "today") && !strings.Contains(lower, "latest") &&
				!strings.Contains(lower, "happening") && !strings.Contains(lower, "happened") && !strings.Contains(lower, "updates") &&
				len(strings.Fields(prompt)) > 3 {
				continue
			}
			best = &s.topics[i]
			bestLen = len(keyword)
		}
	}
	return best
}

func isGenericNewsPrompt(prompt string) bool {
	lower := strings.ToLower(prompt)
	for _, phrase := range []string{"what's the news", "whats the news", "what is the news", "today's news", "todays news", "news today", "daily briefing", "morning briefing", "what happened today", "latest news", "news"} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// CachedNews returns a pre-warmed answer for the prompt, or
// ("", false) on a miss/stale entry. Topic-specific entries win over
// the general briefing; both must have been generated today.
func (s *Scheduler) CachedNews(prompt string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	today := time.Now().Format("2006-01-02")
	if topic := s.matchTopic(prompt); topic != nil {
		if entry, ok := s.answers[topic.ID]; ok && entry.Date == today && strings.TrimSpace(entry.Text) != "" {
			return entry.Text, true
		}
		return "", false
	}
	if isGenericNewsPrompt(prompt) && s.lastBriefingAt.Format("2006-01-02") == today && strings.TrimSpace(s.lastBriefing) != "" {
		return s.lastBriefing, true
	}
	return "", false
}

// CachedTopics reports each configured topic's cache state, for the dashboard.
func (s *Scheduler) CachedTopics() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	lines := make([]string, 0, len(s.topics))
	for _, topic := range s.topics {
		if entry, ok := s.answers[topic.ID]; ok && entry.Date == time.Now().Format("2006-01-02") && strings.TrimSpace(entry.Text) != "" {
			lines = append(lines, fmt.Sprintf("%s: cached %s", topic.ID, entry.At.Format("15:04")))
		} else {
			lines = append(lines, fmt.Sprintf("%s: not cached", topic.ID))
		}
	}
	return lines
}
