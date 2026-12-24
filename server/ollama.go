package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

type OllamaRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	Stream bool   `json:"stream"`
	// System is the agent's identity/persona prompt; empty omits it.
	System string `json:"system,omitempty"`
}

type OllamaResponse struct {
	Response string `json:"response"`
	Done     bool   `json:"done"`
}

type OllamaClient struct {
	Endpoint string
	Model    string
	// SystemPrompt is sent as the system prompt on every request
	// (see system_prompt.go); empty means no system prompt.
	SystemPrompt string
}

func NewOllamaClient(endpoint, model, systemPrompt string) *OllamaClient {
	return &OllamaClient{
		Endpoint:     endpoint,
		Model:        model,
		SystemPrompt: systemPrompt,
	}
}

// Generate implements streaming response from Ollama with proper channel lifecycle management.
// The output channel is always closed on function exit to signal completion to receivers.
// Generate streams tokens from Ollama, honouring ctx cancellation:
// cancelling stops the HTTP request and returns promptly instead of
// blocking forever on a token channel nobody reads.
func (c *OllamaClient) Generate(ctx context.Context, prompt string, tokenChan chan<- string, errChan chan<- error) {
	defer close(tokenChan) // Ensure channel is closed when generator completes

	reqBody := OllamaRequest{
		Model:  c.Model,
		Prompt: prompt,
		Stream: true,
		System: c.SystemPrompt,
	}

	jsonBody, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint+"/api/generate", bytes.NewBuffer(jsonBody))
	if err != nil {
		errChan <- fmt.Errorf("building Ollama request: %w", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			errChan <- fmt.Errorf("failed to connect to Ollama: %w", err)
		}
		return // Channel still closes via defer
	}
	defer resp.Body.Close()

	decoder := json.NewDecoder(resp.Body)
	for {
		if ctx.Err() != nil {
			return
		}
		var response OllamaResponse
		if err := decoder.Decode(&response); err != nil {
			if err == io.EOF || ctx.Err() != nil {
				break // Normal stream end / cancellation; channel closes via defer
			}
			errChan <- fmt.Errorf("error decoding Ollama stream: %w", err)
			return // Channel still closes via defer
		}

		if response.Response != "" {
			select {
			case tokenChan <- response.Response:
			case <-ctx.Done():
				return
			}
		}
		// Empty chunks are the thinking phase's heartbeat; forwarding
		// them would stop the client's Thinking indicator and look
		// like a hang, so only real content is sent.
		if response.Done {
			break // Ollama signals stream complete, defer closes channel
		}
	}
}
