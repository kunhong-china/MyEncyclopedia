package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Agent tool calling: instead of matching prompt strings, ask the model
// itself (fast, think:false) which tools it wants, execute them, then
// stream the final answer with the tool results as context.

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatToolDef struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []chatToolDef `json:"tools"`
	Stream   bool          `json:"stream"`
	Think    bool          `json:"think"`
}

type chatResponse struct {
	Message struct {
		Role      string `json:"role"`
		Content   string `json:"content"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	Done bool `json:"done"`
}

type ToolCall struct {
	Name      string
	Arguments map[string]string
}

var agentTools = []chatToolDef{
	{
		Type: "function",
		Function: chatFunction{
			Name:        "web_search",
			Description: "Search the live web for current information: weather, news, prices, recent events. Use this when the answer depends on up-to-date information rather than general knowledge.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search query"}},"required":["query"]}`),
		},
	},
	{
		Type: "function",
		Function: chatFunction{
			Name:        "wikipedia",
			Description: "Look up a person, place, or topic in Wikipedia for a concise summary.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string","description":"Wikipedia article topic"}},"required":["topic"]}`),
		},
	},
	{
		Type: "function",
		Function: chatFunction{
			Name:        "math",
			Description: "Evaluate an arithmetic expression exactly.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"expression":{"type":"string","description":"Arithmetic expression, e.g. 6 * 7"}},"required":["expression"]}`),
		},
	},
}

func (c *OllamaClient) ChatWithTools(ctx context.Context, prompt string) ([]ToolCall, error) {
	payload, _ := json.Marshal(chatRequest{
		Model:    c.Model,
		Messages: []chatMessage{{Role: "user", Content: prompt}},
		Tools:    agentTools,
		Stream:   false,
		Think:    false,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint+"/api/chat", bytes.NewBuffer(payload))
	if err != nil {
		return nil, fmt.Errorf("building chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chat request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chat returned status %d", resp.StatusCode)
	}
	var decoded chatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decoding chat response: %w", err)
	}
	var calls []ToolCall
	for _, tc := range decoded.Message.ToolCalls {
		args := map[string]string{}
		// Arguments arrive as a JSON object, but some models send a
		// JSON-encoded string instead; handle both.
		if err := json.Unmarshal(tc.Function.Arguments, &args); err != nil {
			var encoded string
			if json.Unmarshal(tc.Function.Arguments, &encoded) == nil {
				_ = json.Unmarshal([]byte(encoded), &args)
			}
		}
		calls = append(calls, ToolCall{Name: tc.Function.Name, Arguments: args})
	}
	return calls, nil
}

func (s *Server) executeToolCall(ctx context.Context, call ToolCall) (string, bool) {
	switch call.Name {
	case "math":
		expr := strings.TrimSpace(call.Arguments["expression"])
		if expr == "" {
			return "", false
		}
		value, err := parseExpression(expr)
		if err != nil {
			return "I could not calculate " + expr + ".", true
		}
		return "The answer is " + formatNumber(value) + ".", true
	case "wikipedia":
		topic := strings.TrimSpace(call.Arguments["topic"])
		if topic == "" || s.wikiBase == "" {
			return "", false
		}
		return fetchWikipediaSummary(s.httpClient, s.wikiBase, topic)
	case "web_search":
		query := strings.TrimSpace(call.Arguments["query"])
		if query == "" || !s.webSearchEnabled {
			return "", false
		}
		results, err := s.searchWeb(ctx, query)
		if err != nil {
			return "", false
		}
		var b strings.Builder
		for i, result := range results {
			fmt.Fprintf(&b, "%d. %s - %s (%s)\n", i+1, result.Title, result.Snippet, result.URL)
		}
		if pages := s.fetchTopSources(ctx, results); len(pages) > 0 {
			b.WriteString("\nSource pages:\n")
			for i, page := range pages {
				fmt.Fprintf(&b, "\n--- Source %d ---\n%s\n", i+1, page)
			}
		}
		return b.String(), true
	}
	return "", false
}

// toolUseLabel renders a human-readable status for a tool call, sent to
// the client as a tool_use message so the thinking indicator can show
// what the agent is doing (e.g. "Searching the web for: ...").
func toolUseLabel(call ToolCall) string {
	switch call.Name {
	case "web_search":
		return "Searching the web for: " + call.Arguments["query"]
	case "wikipedia":
		return "Looking up Wikipedia: " + call.Arguments["topic"]
	case "math":
		return "Calculating: " + call.Arguments["expression"]
	default:
		return "Using tool: " + call.Name
	}
}

// augmentPromptWithResults builds the final-answer prompt from the
// original question plus executed tool results.
func augmentPromptWithResults(prompt string, results []string) string {
	var b strings.Builder
	b.WriteString("You are Project Jarvis, a helpful, child-friendly AI assistant. ")
	b.WriteString("Answer the user's question using the tool results below. ")
	b.WriteString("Do not invent facts that are not in the results. Keep the answer under 120 words. Reply in the same language as the user's question.\n\n")
	b.WriteString("User question: " + prompt + "\n\nTool results:\n")
	for i, result := range results {
		fmt.Fprintf(&b, "\n--- Result %d ---\n%s\n", i+1, result)
	}
	return b.String()
}
