package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"
)

type Scheduler struct {
	lastBriefing   string
	lastBriefingAt time.Time
	newsFeeds      []string
	httpClient     *http.Client
	mu             sync.RWMutex
}

func NewScheduler() *Scheduler {
	return NewSchedulerWithFeeds(parseFeedURLs(getEnv("NEWS_FEEDS", "")), &http.Client{Timeout: 15 * time.Second})
}

func NewSchedulerWithFeeds(feeds []string, client *http.Client) *Scheduler {
	return &Scheduler{newsFeeds: feeds, httpClient: client}
}

// StartDailyCron runs a ticker that checks for 6:00 AM every day
func (s *Scheduler) StartDailyCron(ollamaClient *OllamaClient) {
	go func() {
		log.Printf("⏰ Daily briefing scheduler started (triggers at 6:00 AM)")

		for {
			now := time.Now()
			// Check if it is exactly 6:00 AM (within a 1-minute window)
			if isBriefingTime(now) {
				log.Printf("📰 Executing scheduled 6 AM briefing generation...")
				s.generateBriefing(ollamaClient)
				// Sleep for 61 seconds to avoid triggering multiple times in the same minute
				time.Sleep(61 * time.Second)
			}
			// Check every 30 seconds
			time.Sleep(30 * time.Second)
		}
	}()
}

func (s *Scheduler) generateBriefing(client *OllamaClient) {
	now := time.Now()
	dateStr := now.Format("January 2, 2006")

	items, err := FetchNews(s.httpClient, s.newsFeeds, 5)
	if err != nil {
		log.Printf("News feeds unavailable (%v); generating briefing without headlines", err)
	} else if len(items) > 0 {
		log.Printf("Fetched %d news headlines", len(items))
	}
	prompt := formatBriefingPrompt(dateStr, items)

	tokenChan := make(chan string)
	errChan := make(chan error, 1)

	var fullResponse string
	go client.Generate(context.Background(), prompt, tokenChan, errChan)

loop:
	for {
		select {
		case token, ok := <-tokenChan:
			if !ok {
				break loop
			}
			fullResponse += token
		case err := <-errChan:
			log.Printf("❌ Scheduler error generating briefing: %v", err)
			return
		}
	}

	s.mu.Lock()
	s.lastBriefing = fullResponse
	s.lastBriefingAt = time.Now()
	s.mu.Unlock()

	log.Printf("✅ Daily briefing cached successfully (%d chars)", len(fullResponse))
}

func (s *Scheduler) GetCachedBriefing() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastBriefing
}

// LastBriefingAt reports when the cached briefing was generated (zero if none).
func (s *Scheduler) LastBriefingAt() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastBriefingAt
}
