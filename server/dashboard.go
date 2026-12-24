package main

import (
	"html/template"
	"net/http"
	"time"
)

// handleDashboard renders a minimal read-only status page (no assets,
// no JavaScript) so the server can be checked from any browser.
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request, scheduler *Scheduler) {
	type view struct {
		Model          string
		Endpoint       string
		ActiveClients  int
		BriefingAt     string
		BriefingCached bool
		Briefing       string
		Topics         []string
	}
	briefing := scheduler.GetCachedBriefing()
	v := view{
		Model:          s.ollamaClient.Model,
		Endpoint:       s.ollamaClient.Endpoint,
		ActiveClients:  s.clientCount(),
		BriefingCached: briefing != "",
		Briefing:       briefing,
		Topics:         scheduler.CachedTopics(),
	}
	if at := scheduler.LastBriefingAt(); !at.IsZero() {
		v.BriefingAt = at.Format(time.RFC3339)
	} else {
		v.BriefingAt = "never (next pre-warm at 05:30)"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashboardTemplate.Execute(w, v)
}

var dashboardTemplate = template.Must(template.New("dashboard").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Jarvis Server</title></head>
<body><h1>Jarvis Server</h1>
<ul>
<li>Model: {{.Model}}</li>
<li>Ollama: {{.Endpoint}}</li>
<li>Active clients: {{.ActiveClients}}</li>
<li>Last briefing: {{.BriefingAt}}</li>
</ul>
{{range .Topics}}<ul><li>{{.}}</li></ul>{{end}}
{{if .BriefingCached}}<h2>Latest briefing</h2><p>{{.Briefing}}</p>
{{else}}<p>No briefing cached yet.</p>{{end}}
</body></html>`))
