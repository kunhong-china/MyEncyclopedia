package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSelectNewsTopics(t *testing.T) {
	if got := selectNewsTopics(""); len(got) != len(defaultNewsTopicIDs) {
		t.Fatalf("default topics = %+v", got)
	}
	got := selectNewsTopics("nba,china,nba,bogus")
	if len(got) != 2 || got[0].ID != "nba" || got[1].ID != "china" {
		t.Fatalf("selectNewsTopics = %+v, want [nba china]", got)
	}
	if got := selectNewsTopics("bogus"); len(got) != len(defaultNewsTopicIDs) {
		t.Fatalf("all-unknown should fall back to defaults, got %+v", got)
	}
}

func TestCachedNewsMatchesTopicsAndGeneric(t *testing.T) {
	s := NewScheduler()
	now := time.Now()
	s.answers["nba"] = cachedAnswer{Text: "NBA answer", At: now, Date: now.Format("2006-01-02")}
	s.answers["china"] = cachedAnswer{Text: "China answer", At: now, Date: now.Format("2006-01-02")}
	s.lastBriefing = "General briefing"
	s.lastBriefingAt = now

	for prompt, want := range map[string]string{
		"What's the NBA news?":        "NBA answer",
		"China news today?":           "China answer",
		"What happened in China?":     "China answer",
		"What's the news?":            "General briefing",
		"Tell me about China":         "",
		"How many players on a team?": "",
	} {
		got, ok := s.CachedNews(prompt)
		if want == "" {
			if ok {
				t.Errorf("CachedNews(%q) = %q, want miss", prompt, got)
			}
		} else if !ok || got != want {
			t.Errorf("CachedNews(%q) = %q,%v want %q", prompt, got, ok, want)
		}
	}
}

func TestCachedNewsRejectsStaleEntries(t *testing.T) {
	s := NewScheduler()
	s.answers["nba"] = cachedAnswer{Text: "yesterday", At: time.Now().AddDate(0, 0, -1), Date: time.Now().AddDate(0, 0, -1).Format("2006-01-02")}
	if got, ok := s.CachedNews("NBA news?"); ok {
		t.Errorf("stale cache served: %q", got)
	}
}

func TestGenerateTopicUsesAgentWebSearch(t *testing.T) {
	var recorded string
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"","tool_calls":[
		{"id":"1","function":{"name":"web_search","arguments":{"query":"NBA news today"}}}
	]},"done":true}`, &recorded)
	defer ollama.Close()

	srv := NewServer(ollama.URL, "test-model")
	srv.moliBin = writeFakeMoliSearch(t)
	srv.webSearchEnabled = true
	scheduler := NewSchedulerWithTopics([]NewsTopic{allNewsTopics[3]}) // nba
	scheduler.generateTopic(srv, allNewsTopics[3])

	if got, ok := scheduler.CachedNews("NBA news?"); !ok || got != "It is sunny." {
		t.Fatalf("CachedNews(NBA) = %q,%v, want cached streamed answer", got, ok)
	}
	if !strings.Contains(recorded, "Bureau of Meteorology") || strings.Contains(recorded, "Sunny on Tuesday") {
		t.Errorf("topic prompt not authoritative-grounded: %s", recorded)
	}
}

func TestGenerateTopicLeavesUncachedWhenSearchFails(t *testing.T) {
	ollama := chatMock(t, `{"message":{"role":"assistant","content":""},"done":true}`, nil)
	defer ollama.Close()
	srv := NewServer(ollama.URL, "test-model")
	srv.moliBin = writeFakeMoli(t, "", 1)
	srv.webSearchEnabled = true
	scheduler := NewSchedulerWithTopics([]NewsTopic{allNewsTopics[3]})
	scheduler.generateTopic(srv, allNewsTopics[3])
	if _, ok := scheduler.CachedNews("NBA news?"); ok {
		t.Error("failed search must not cache a topic answer")
	}
}

func TestGeneratePrewarmPopulatesAllTopics(t *testing.T) {
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"","tool_calls":[
		{"id":"1","function":{"name":"web_search","arguments":{"query":"top news today"}}}
	]},"done":true}`, nil)
	defer ollama.Close()
	srv := NewServer(ollama.URL, "test-model")
	srv.moliBin = writeFakeMoliSearch(t)
	srv.webSearchEnabled = true
	scheduler := NewSchedulerWithTopics(allNewsTopics)
	scheduler.generatePrewarm(srv)

	if got := scheduler.GetCachedBriefing(); got != "It is sunny." {
		t.Fatalf("general briefing = %q", got)
	}
	for _, topic := range allNewsTopics {
		prompt := topic.Label + "?"
		if got, ok := scheduler.CachedNews(prompt); !ok || got != "It is sunny." {
			t.Errorf("CachedNews(%q) = %q,%v, want cached answer", prompt, got, ok)
		}
	}
}

func TestCachedNewsServedOverWebSocketWithoutAgent(t *testing.T) {
	ollama := chatMock(t, `{"message":{"role":"assistant","content":"","tool_calls":[
		{"id":"1","function":{"name":"web_search","arguments":{"query":"NBA news today"}}}
	]},"done":true}`, nil)
	defer ollama.Close()
	srv := NewServer(ollama.URL, "test-model")
	srv.moliBin = writeFakeMoliSearch(t)
	srv.webSearchEnabled = true
	scheduler := NewSchedulerWithTopics([]NewsTopic{allNewsTopics[3]})
	scheduler.generateTopic(srv, allNewsTopics[3])

	app := httptest.NewServer(newRouter(srv, scheduler))
	defer app.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(Message{Type: "prompt", Content: "NBA news?"}); err != nil {
		t.Fatal(err)
	}
	var spoken string
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var msg Message
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read: %v", err)
		}
		if msg.Type == "tool_use" {
			t.Fatalf("cached answer must not go through the agent, got tool_use %q", msg.Content)
		}
		if msg.Type == "response_token" {
			spoken += msg.Content
		}
		if msg.Type == "response_done" {
			break
		}
	}
	if spoken != "It is sunny." {
		t.Fatalf("spoken = %q, want cached answer", spoken)
	}
}
