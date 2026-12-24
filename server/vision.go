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
	// The vision model thinks before answering, and Ollama's
	// default 8192-token generation cap is not enough for hard
	// frames: it returns HTTP 200 with an empty content field and
	// done_reason "length" after ~80 s of pure thinking (seen live
	// on a phone-screen photo; a plain retry with the same cap
	// fails identically). Escalate the cap instead of retrying
	// unchanged: a fast pass first, then a deep-think fallback.
	var lastErr error
	for _, numPredict := range []int{16384, 32768} {
		description, err := s.describeImageOnce(req, numPredict)
		if err == nil {
			return description, nil
		}
		lastErr = err
		log.Printf("📷 Vision attempt (num_predict=%d) failed (%v); escalating...", numPredict, err)
		time.Sleep(2 * time.Second)
	}
	return "", lastErr
}

func (s *Server) describeImageOnce(req visionRequest, numPredict int) (string, error) {
	payload, _ := json.Marshal(map[string]any{
		"model":  s.visionModel,
		"stream": false,
		"options": map[string]any{
			"num_predict": numPredict,
		},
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
		Error      string `json:"error"`
		DoneReason string `json:"done_reason"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil || decoded.Message.Content == "" {
		if decoded.Error != "" {
			return "", fmt.Errorf("vision model error: %s", decoded.Error)
		}
		if decoded.DoneReason == "length" {
			return "", fmt.Errorf("vision model hit the %d-token generation cap while thinking", numPredict)
		}
		return "", fmt.Errorf("vision model returned an empty response")
	}
	return decoded.Message.Content, nil
}
