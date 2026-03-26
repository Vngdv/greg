package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"greg/internal/config"
)

const completionsPath = "/chat/completions"
const embeddingsPath = "/embeddings"

type Client struct {
	baseURL         string
	apiKey          string
	model           string
	embeddingModel  string
	enableWebSearch bool
	webSearchEngine string
	httpClient      *http.Client
	logger          *slog.Logger
}

type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type chatCompletionRequest struct {
	Model    string           `json:"model"`
	Messages []Message        `json:"messages"`
	Plugins  []pluginConfig   `json:"plugins,omitempty"`
	Tools    []ToolDefinition `json:"tools,omitempty"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Message struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []ToolCall      `json:"tool_calls,omitempty"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type ChatResult struct {
	Content   string
	ToolCalls []ToolCall
}

type embeddingsRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
}

type embeddingsResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

type ToolDefinition struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolFunctionCall `json:"function"`
}

type ToolFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type pluginConfig struct {
	ID     string `json:"id"`
	Engine string `json:"engine,omitempty"`
}

type ImageURL struct {
	URL string `json:"url"`
}

func NewClient(cfg config.Config, logger *slog.Logger) *Client {
	return &Client{
		baseURL:         strings.TrimRight(cfg.OpenRouterBaseURL, "/"),
		apiKey:          cfg.OpenRouterAPIKey,
		model:           cfg.OpenRouterModel,
		embeddingModel:  cfg.OpenRouterEmbeddingModel,
		enableWebSearch: cfg.OpenRouterEnableWebSearch,
		webSearchEngine: strings.TrimSpace(cfg.OpenRouterWebSearchEngine),
		httpClient: &http.Client{
			Timeout: cfg.RequestTimeout,
		},
		logger: logger,
	}
}

func (c *Client) Complete(ctx context.Context, messages []Message) (string, error) {
	return c.CompleteWithModel(ctx, "", messages)
}

func (c *Client) CompleteWithModel(ctx context.Context, model string, messages []Message) (string, error) {
	result, err := c.ChatWithModel(ctx, model, messages, nil)
	if err != nil {
		return "", err
	}

	content := strings.TrimSpace(result.Content)
	if content == "" {
		return "", fmt.Errorf("openrouter response content was empty")
	}

	return content, nil
}

func (c *Client) Chat(ctx context.Context, messages []Message, tools []ToolDefinition) (ChatResult, error) {
	return c.ChatWithModel(ctx, "", messages, tools)
}

func (c *Client) ChatWithModel(ctx context.Context, model string, messages []Message, tools []ToolDefinition) (ChatResult, error) {
	effectiveModel := c.chatModel(model)
	if c.logger != nil {
		c.logger.Debug("starting openrouter chat completion",
			"model", effectiveModel,
			"message_count", len(messages),
			"tool_count", len(tools),
			"plugin_count", len(c.plugins()),
		)
	}

	payload := chatCompletionRequest{
		Model:    effectiveModel,
		Messages: messages,
		Plugins:  c.plugins(),
		Tools:    tools,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return ChatResult{}, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+completionsPath, bytes.NewReader(body))
	if err != nil {
		return ChatResult{}, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Title", "greg")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ChatResult{}, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ChatResult{}, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return ChatResult{}, fmt.Errorf("openrouter returned %s: %s", resp.Status, strings.TrimSpace(string(responseBody)))
	}

	var decoded chatCompletionResponse
	if err := json.Unmarshal(responseBody, &decoded); err != nil {
		return ChatResult{}, fmt.Errorf("decode response: %w", err)
	}

	if decoded.Error != nil && decoded.Error.Message != "" {
		return ChatResult{}, fmt.Errorf("openrouter error: %s", decoded.Error.Message)
	}

	if len(decoded.Choices) == 0 {
		return ChatResult{}, fmt.Errorf("openrouter response did not include any choices")
	}

	content, err := extractContent(decoded.Choices[0].Message.Content)
	if err != nil {
		return ChatResult{}, err
	}

	result := ChatResult{
		Content:   strings.TrimSpace(content),
		ToolCalls: decoded.Choices[0].Message.ToolCalls,
	}

	if result.Content == "" && len(result.ToolCalls) == 0 {
		return ChatResult{}, fmt.Errorf("openrouter response did not include content or tool calls")
	}

	if c.logger != nil {
		c.logger.Debug("completed openrouter chat completion",
			"model", effectiveModel,
			"tool_call_count", len(result.ToolCalls),
			"content_preview", previewLogContent(result.Content),
		)
	}

	return result, nil
}

func (c *Client) EmbedTexts(ctx context.Context, inputs []string) ([][]float64, error) {
	if len(inputs) == 0 {
		return nil, nil
	}

	payload := embeddingsRequest{
		Model:          c.embeddingModel,
		Input:          inputs,
		EncodingFormat: "float",
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal embeddings request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+embeddingsPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create embeddings request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Title", "greg")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do embeddings request: %w", err)
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("read embeddings response: %w", err)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("openrouter embeddings returned %s: %s", resp.Status, strings.TrimSpace(string(responseBody)))
	}

	var decoded embeddingsResponse
	if err := json.Unmarshal(responseBody, &decoded); err != nil {
		return nil, fmt.Errorf("decode embeddings response: %w", err)
	}
	if decoded.Error != nil && decoded.Error.Message != "" {
		return nil, fmt.Errorf("openrouter embeddings error: %s", decoded.Error.Message)
	}
	if len(decoded.Data) != len(inputs) {
		return nil, fmt.Errorf("expected %d embeddings, got %d", len(inputs), len(decoded.Data))
	}

	vectors := make([][]float64, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		vectors = append(vectors, item.Embedding)
	}

	return vectors, nil
}

func extractContent(raw json.RawMessage) (string, error) {
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "" || trimmed == "null" {
		return "", nil
	}

	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}

	var parts []ContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var builder strings.Builder
		for _, part := range parts {
			if part.Type == "text" || part.Type == "" {
				builder.WriteString(part.Text)
			}
		}
		return builder.String(), nil
	}

	return "", fmt.Errorf("unsupported response content format")
}

func previewLogContent(value string) string {
	value = strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if value == "" {
		return ""
	}
	if len(value) <= 180 {
		return value
	}
	return value[:177] + "..."
}

func TextMessage(role, text string) Message {
	return Message{
		Role:    role,
		Content: text,
	}
}

func PartsMessage(role string, parts []ContentPart) Message {
	filtered := make([]ContentPart, 0, len(parts))
	for _, part := range parts {
		if part.Type == "text" && strings.TrimSpace(part.Text) == "" {
			continue
		}
		if part.Type == "image_url" && (part.ImageURL == nil || strings.TrimSpace(part.ImageURL.URL) == "") {
			continue
		}
		filtered = append(filtered, part)
	}

	if len(filtered) == 1 && filtered[0].Type == "text" {
		return TextMessage(role, filtered[0].Text)
	}

	return Message{
		Role:    role,
		Content: filtered,
	}
}

func TextPart(text string) ContentPart {
	return ContentPart{
		Type: "text",
		Text: text,
	}
}

func ImageURLPart(url string) ContentPart {
	return ContentPart{
		Type: "image_url",
		ImageURL: &ImageURL{
			URL: url,
		},
	}
}

func AssistantToolCallsMessage(content string, toolCalls []ToolCall) Message {
	return Message{
		Role:      "assistant",
		Content:   strings.TrimSpace(content),
		ToolCalls: toolCalls,
	}
}

func ToolResultMessage(toolCallID, content string) Message {
	return Message{
		Role:       "tool",
		ToolCallID: toolCallID,
		Content:    content,
	}
}

func NewTestClient(baseURL, apiKey, model string, timeout time.Duration, logger *slog.Logger) *Client {
	return &Client{
		baseURL:        baseURL,
		apiKey:         apiKey,
		model:          model,
		embeddingModel: model,
		httpClient: &http.Client{
			Timeout: timeout,
		},
		logger: logger,
	}
}

func (c *Client) plugins() []pluginConfig {
	if !c.enableWebSearch {
		return nil
	}

	plugin := pluginConfig{ID: "web"}
	if c.webSearchEngine != "" {
		plugin.Engine = c.webSearchEngine
	}

	return []pluginConfig{plugin}
}

func (c *Client) chatModel(override string) string {
	override = strings.TrimSpace(override)
	if override != "" {
		return override
	}
	return c.model
}
