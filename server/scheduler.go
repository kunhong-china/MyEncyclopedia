package main

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"
)

type Scheduler struct {
	lastBriefing   string
	lastBriefingAt time.Time
	answers        map[string]cachedAnswer
	topics         []NewsTopic
	memoryPath     string
	prewarmHour    int
	prewarmMinute  int
	fromMemory     bool
	mu             sync.RWMutex
}

func NewScheduler() *Scheduler {
	path := getEnv("PREWARM_MEMORY_FILE", "memory/prewarm.json")
	s := NewSchedulerWithTopics(selectNewsTopics(getEnv("NEWS_TOPICS", "")))
	s.memoryPath = path
	s.prewarmHour, s.prewarmMinute = 5, 30
	return s
}

func NewSchedulerWithTopics(topics []NewsTopic) *Scheduler {
	return &Scheduler{answers: map[string]cachedAnswer{}, topics: topics}
}

// StartDailyCron pre-warms the morning cache in the window after
// the configured pre-warm time (default 05:30, 90 minutes), so
// topic answers are ready before the user asks. The memory file is
// loaded at startup and again before each daily run.
func (s *Scheduler) StartDailyCron(server *Server) {
	go func() {
		s.loadPrewarmMemory()
		log.Printf("⏰ Morning pre-warm scheduler started")
		prewarmed := ""

		for {
			now := time.Now()
			today := now.Format("2006-01-02")
			if today != prewarmed && s.inPrewarmWindow(now) {
				prewarmed = today
				log.Printf("📰 Pre-warming morning cache...")
				s.generatePrewarm(server)
				// Sleep for 61 seconds to avoid triggering multiple times in the same minute
				time.Sleep(61 * time.Second)
			}
			// Check every 30 seconds
			time.Sleep(30 * time.Second)
		}
	}()
}

// generatePrewarm generates the general briefing and one cached
// answer per topic, sequentially: the single local model should not
// be driven in parallel.
// inPrewarmWindow reports whether now is at/after the configured
// pre-warm time and within 90 minutes of it.
func (s *Scheduler) inPrewarmWindow(now time.Time) bool {
	s.mu.RLock()
	hour, minute := s.prewarmHour, s.prewarmMinute
	s.mu.RUnlock()
	start := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	return !now.Before(start) && now.Before(start.Add(90*time.Minute))
}

func (s *Scheduler) generatePrewarm(server *Server) {
	if s.fromMemory {
		s.loadPrewarmMemory()
	}
	s.generateBriefing(server)
	for _, topic := range s.topics {
		s.generateTopic(server, topic)
	}
	log.Printf("📰 Pre-warm complete (%d topics configured)", len(s.topics))
}

func (s *Scheduler) generateBriefing(server *Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dateStr := time.Now().Format("January 2, 2006")
	prompt, grounded := server.briefingPrompt(ctx, dateStr)
	if grounded {
		log.Printf("📰 Briefing grounded in web search results")
	} else {
		log.Printf("📰 No web search results; using generated fallback briefing")
	}
	text, err := collectGeneration(server, ctx, prompt)
	if err != nil {
		log.Printf("❌ Scheduler error generating briefing: %v", err)
		return
	}
	if strings.TrimSpace(text) == "" {
		log.Printf("❌ Scheduler generated an empty briefing; keeping previous cache")
		return
	}
	s.mu.Lock()
	s.lastBriefing = text
	s.lastBriefingAt = time.Now()
	s.mu.Unlock()
	log.Printf("✅ Daily briefing cached successfully (%d chars)", len(text))
}

// generateTopic caches one topic's answer. Unlike the general
// briefing it does not fall back to an ungrounded answer: a topic
// with no search results is left uncached so the live agent handles
// it instead of serving a hallucination.
func (s *Scheduler) generateTopic(server *Server, topic NewsTopic) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	prompt, grounded := server.topicPrompt(ctx, topic, time.Now().Format("January 2, 2006"))
	if !grounded {
		log.Printf("📰 %s: no search results; leaving uncached", topic.ID)
		return
	}
	text, err := collectGeneration(server, ctx, prompt)
	if err != nil {
		log.Printf("❌ Scheduler error generating %s: %v", topic.ID, err)
		return
	}
	if strings.TrimSpace(text) == "" {
		log.Printf("❌ Scheduler generated an empty %s answer; leaving uncached", topic.ID)
		return
	}
	s.mu.Lock()
	s.answers[topic.ID] = cachedAnswer{Text: text, At: time.Now(), Date: time.Now().Format("2006-01-02")}
	s.mu.Unlock()
	log.Printf("✅ %s cached successfully (%d chars)", topic.ID, len(text))
}

// collectGeneration drains a streaming Generate call into one string.
func collectGeneration(server *Server, ctx context.Context, prompt string) (string, error) {
	tokenChan := make(chan string)
	errChan := make(chan error, 1)
	go server.ollamaClient.Generate(ctx, prompt, tokenChan, errChan)
	var fullResponse string
loop:
	for {
		select {
		case token, ok := <-tokenChan:
			if !ok {
				break loop
			}
			fullResponse += token
		case err := <-errChan:
			return "", err
		}
	}
	return fullResponse, nil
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
