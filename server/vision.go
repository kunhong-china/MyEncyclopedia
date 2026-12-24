package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// Vision is plumbing, not a bundled model: when VISION_MODEL is unset
// the endpoint returns 503 so the client falls back gracefully. When
// set, frames are forwarded to Ollama's /api/chat with the image attached.

type visionRequest struct {
	Image  string `json:"image"`
	Prompt string `json:"prompt"`
}

type visionResponse struct {
	Description string `json:"description"`
	Error       string `json:"error,omitempty"`
}

func (s *Server) handleVision(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(visionResponse{Error: "method not allowed"})
		return
	}
	if strings.TrimSpace(s.visionModel) == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(visionResponse{Error: "vision not configured: set VISION_MODEL"})
		return
	}
	var req visionRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 20<<20))
	if err != nil || json.Unmarshal(body, &req) != nil || strings.TrimSpace(req.Image) == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(visionResponse{Error: "bad request: expected JSON with a non-empty image"})
		return
	}
	if req.Prompt == "" {
		req.Prompt = "Describe what you can see."
	}
	started := time.Now()
	description, err := s.describeImage(req)
	if err != nil {
		log.Printf("📷 Vision failed (model %s, %s): %v", s.visionModel, time.Since(started).Round(time.Second), err)
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(visionResponse{Error: err.Error()})
		return
	}
	log.Printf("📷 Vision ok (model %s, %s, %d chars)", s.visionModel, time.Since(started).Round(time.Second), len(description))
	_ = json.NewEncoder(w).Encode(visionResponse{Description: description})
}

func (s *Server) describeImage(req visionRequest) (string, error) {
	// Thinking models occasionally return HTTP 200 with an empty
	// content field (seen live: 78 s, then a clean 29 s answer for
	// the same frame). Retry once before surfacing a 502.
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		description, err := s.describeImageOnce(req)
		if err == nil {
			return description, nil
		}
		lastErr = err
		if attempt < 2 {
			log.Printf("📷 Vision attempt %d failed (%v); retrying...", attempt, err)
			time.Sleep(2 * time.Second)
		}
	}
	return "", lastErr
}

func (s *Server) describeImageOnce(req visionRequest) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"model":  s.visionModel,
		"stream": false,
		"messages": []map[string]any{{
			"role":    "user",
			"content": req.Prompt,
			"images":  []string{req.Image},
		}},
	})
	resp, err := s.visionHTTPClient.Post(s.ollamaClient.Endpoint+"/api/chat", "application/json", bytes.NewBuffer(payload))
	if err != nil {
		return "", fmt.Errorf("vision model unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vision model returned status %d", resp.StatusCode)
	}
	var decoded struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil || decoded.Message.Content == "" {
		if decoded.Error != "" {
			return "", fmt.Errorf("vision model error: %s", decoded.Error)
		}
		return "", fmt.Errorf("vision model returned an empty response")
	}
	return decoded.Message.Content, nil
}
