package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVisionDisabledReturns503(t *testing.T) {
	app := httptest.NewServer(newRouter(NewServer("http://127.0.0.1:1", "m"), NewScheduler()))
	defer app.Close()
	resp, err := app.Client().Post(app.URL+"/vision", "application/json", strings.NewReader(`{"image":"QUJD"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when VISION_MODEL unset", resp.StatusCode)
	}
}

func TestVisionForwardsToOllamaChat(t *testing.T) {
	var gotModel, gotImage string
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Images []string `json:"images"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		gotModel, gotImage = payload.Model, payload.Messages[0].Images[0]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]string{"role": "assistant", "content": "A cat sitting by a window."},
		})
	}))
	defer ollama.Close()

	server := NewServer(ollama.URL, "chat-model")
	server.visionModel = "vision-test"
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	resp, err := app.Client().Post(app.URL+"/vision", "application/json", strings.NewReader(`{"image":"QUJD","prompt":"What is this?"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out visionResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Description != "A cat sitting by a window." || gotModel != "vision-test" || gotImage != "QUJD" {
		t.Fatalf("description=%q model=%q image=%q", out.Description, gotModel, gotImage)
	}
}

func TestVisionRetriesEmptyResponse(t *testing.T) {
	calls := 0
	var numPredicts []int
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Options struct {
				NumPredict int `json:"num_predict"`
			} `json:"options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		numPredicts = append(numPredicts, payload.Options.NumPredict)
		calls++
		content := ""
		if calls > 1 {
			content = "A cat sitting by a window."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]string{"role": "assistant", "content": content},
		})
	}))
	defer ollama.Close()

	server := NewServer(ollama.URL, "chat-model")
	server.visionModel = "vision-test"
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()

	resp, err := app.Client().Post(app.URL+"/vision", "application/json", strings.NewReader(`{"image":"QUJD","prompt":"What is this?"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after retry", resp.StatusCode)
	}
	var out visionResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Description != "A cat sitting by a window." || calls != 2 {
		t.Fatalf("description=%q calls=%d, want description after 2 calls", out.Description, calls)
	}
	// An empty first pass means the model ran out of generation
	// budget while thinking, so the retry must raise the cap.
	if len(numPredicts) != 2 || numPredicts[0] != 16384 || numPredicts[1] != 32768 {
		t.Fatalf("num_predict sequence = %v, want [16384 32768]", numPredicts)
	}
}

func TestVisionRejectsBadRequest(t *testing.T) {
	server := NewServer("http://127.0.0.1:1", "m")
	server.visionModel = "vision-test"
	app := httptest.NewServer(newRouter(server, NewScheduler()))
	defer app.Close()
	resp, err := app.Client().Post(app.URL+"/vision", "application/json", strings.NewReader(`{"prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for missing image", resp.StatusCode)
	}
}
