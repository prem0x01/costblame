package narrative

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// OpenAICompatible generates narratives via any OpenAI-compatible
// chat-completions endpoint: OpenAI itself, Ollama, vLLM, LM Studio, Groq,
// Mistral, OpenRouter, and most other hosted or local LLM servers.
type OpenAICompatible struct {
	baseURL string
	apiKey  string
	model   string
	client  *http.Client
}

// NewOpenAICompatible creates a generator that POSTs to {baseURL}/chat/completions.
// apiKey may be empty for local servers that don't require authentication.
func NewOpenAICompatible(baseURL, apiKey, model string) *OpenAICompatible {
	return &OpenAICompatible{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		model:   model,
		client:  &http.Client{Timeout: 60 * time.Second},
	}
}

type chatRequest struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens,omitempty"`
	MaxOutput int           `json:"max_completion_tokens,omitempty"` // what newer OpenAI models call it
	Messages  []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Generate asks the model to explain the edge.
func (g *OpenAICompatible) Generate(ctx context.Context, edge models.BlameEdge) (string, error) {
	system, user := BuildPrompt(edge)
	req := chatRequest{Model: g.model, MaxTokens: maxTokens,
		Messages: []chatMessage{{Role: "system", Content: system}, {Role: "user", Content: user}}}
	text, err := g.chat(ctx, req)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusBadRequest && strings.Contains(se.Msg, "max_completion_tokens") {
		req.MaxTokens, req.MaxOutput = 0, maxTokens
		text, err = g.chat(ctx, req)
	}
	return text, err
}

func (g *OpenAICompatible) chat(ctx context.Context, in chatRequest) (string, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if g.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.apiKey)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("asking the AI server: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("reading the AI server's reply: %w", err)
	}

	var cr chatResponse
	decodeErr := json.Unmarshal(raw, &cr)
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		if decodeErr == nil && cr.Error != nil {
			msg = cr.Error.Message
		}
		return "", &StatusError{Code: resp.StatusCode, Msg: msg}
	}
	if decodeErr != nil {
		return "", fmt.Errorf("the AI server's reply is not in the OpenAI format: %w", decodeErr)
	}
	if len(cr.Choices) == 0 {
		return "", errEmpty
	}
	if cr.Choices[0].FinishReason == "length" {
		return "", errors.New("the AI ran out of room before finishing its reply")
	}
	return cr.Choices[0].Message.Content, nil
}
