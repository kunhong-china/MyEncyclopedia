package main

import (
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewsItem is one headline distilled from an RSS/Atom feed.
type NewsItem struct {
	Title       string
	Link        string
	Description string
	Source      string
}

type rssDocument struct {
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title string `xml:"title"`
	Link  string `xml:"link"`
	// innerxml keeps any HTML markup so stripTags can clean it.
	Description struct {
		Inner string `xml:",innerxml"`
	} `xml:"description"`
}

type atomDocument struct {
	Entries []struct {
		Title string `xml:"title"`
		Links []struct {
			Href string `xml:"href,attr"`
		} `xml:"link"`
		Summary string `xml:"summary"`
	} `xml:"entry"`
}

func parseRSSFeed(data []byte, source string) ([]NewsItem, error) {
	var doc rssDocument
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	items := make([]NewsItem, 0, len(doc.Channel.Items))
	for _, item := range doc.Channel.Items {
		title := strings.TrimSpace(item.Title)
		if title == "" {
			continue
		}
		items = append(items, NewsItem{
			Title: title, Link: strings.TrimSpace(item.Link),
			Description: stripTags(item.Description.Inner), Source: source,
		})
	}
	if len(items) > 0 {
		return items, nil
	}
	// Fall back to Atom.
	var atom atomDocument
	if err := xml.Unmarshal(data, &atom); err != nil || len(atom.Entries) == 0 {
		return nil, fmt.Errorf("no RSS or Atom items found")
	}
	for _, entry := range atom.Entries {
		link := ""
		if len(entry.Links) > 0 {
			link = entry.Links[0].Href
		}
		items = append(items, NewsItem{
			Title: strings.TrimSpace(entry.Title), Link: link,
			Description: stripTags(entry.Summary), Source: source,
		})
	}
	return items, nil
}

func stripTags(text string) string {
	if !strings.Contains(text, "<") {
		return strings.TrimSpace(html.UnescapeString(text))
	}
	var b strings.Builder
	depth := 0
	for _, r := range text {
		switch r {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return strings.Join(strings.Fields(html.UnescapeString(b.String())), " ")
}

func fetchRSSFeed(client *http.Client, feedURL string) ([]NewsItem, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Get(feedURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("feed %s: status %d", feedURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	source := feedURL
	if u, err := url.Parse(feedURL); err == nil && u.Host != "" {
		source = u.Host
	}
	return parseRSSFeed(body, source)
}

// FetchNews fetches every feed best-effort (a dead feed is skipped),
// de-duplicates by title and caps the result. With no feeds it returns
// no items and no error; with feeds it errors only if every feed failed.
func FetchNews(client *http.Client, feedURLs []string, maxItems int) ([]NewsItem, error) {
	var all []NewsItem
	seen := map[string]bool{}
	failures := 0
	for _, feedURL := range feedURLs {
		items, err := fetchRSSFeed(client, feedURL)
		if err != nil {
			failures++
			continue
		}
		for _, item := range items {
			if seen[item.Title] {
				continue
			}
			seen[item.Title] = true
			all = append(all, item)
			if maxItems > 0 && len(all) >= maxItems {
				return all, nil
			}
		}
	}
	if len(feedURLs) > 0 && len(all) == 0 && failures == len(feedURLs) {
		return nil, fmt.Errorf("all %d news feeds failed", failures)
	}
	return all, nil
}

func parseFeedURLs(value string) []string {
	var feeds []string
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			feeds = append(feeds, trimmed)
		}
	}
	return feeds
}

func formatBriefingPrompt(date string, items []NewsItem) string {
	if len(items) == 0 {
		return "You are Project Jarvis, a helpful AI assistant. Generate a concise, child-friendly daily briefing for " +
			date + ". Include one fun science fact, a motivational quote for the day, and a brief weather reminder to check conditions. Keep it under 100 words and format it as a cheerful greeting."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are Project Jarvis, a helpful AI assistant. Write a concise, child-friendly daily news briefing for %s (under 120 words, cheerful greeting). Summarise only these headlines, in kid-friendly words, and do not invent facts beyond them:\n", date)
	for i, item := range items {
		if i >= 5 {
			break
		}
		fmt.Fprintf(&b, "%d. %s\n", i+1, item.Title)
	}
	return b.String()
}

func isBriefingTime(now time.Time) bool {
	return now.Hour() == 6 && now.Minute() == 0
}
