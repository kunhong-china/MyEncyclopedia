package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardShowsStatusAndBriefing(t *testing.T) {
	server := NewServer("http://ollama.example:11434", "gemma4:31b")
	scheduler := NewScheduler()
	rec := httptest.NewRecorder()
	newRouter(server, scheduler).ServeHTTP(rec, httptest.NewRequest("GET", "/dashboard", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("dashboard = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if body := rec.Body.String(); !strings.Contains(body, "gemma4:31b") || !strings.Contains(body, "No briefing cached yet.") {
		t.Errorf("dashboard missing model/empty-briefing notice: %s", body)
	}

	scheduler.lastBriefing = "Good morning! <b>News</b> & fun."
	rec = httptest.NewRecorder()
	newRouter(server, scheduler).ServeHTTP(rec, httptest.NewRequest("GET", "/dashboard", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "Good morning!") || strings.Contains(body, "<b>News</b>") {
		t.Errorf("dashboard should escape briefing HTML: %s", body)
	}
}
