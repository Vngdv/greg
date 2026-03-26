package openrouter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompleteSendsRequestAndParsesStringContent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("Authorization"), "Bearer api-key"; got != want {
			t.Fatalf("expected authorization header %q, got %q", want, got)
		}

		var payload struct {
			Model    string         `json:"model"`
			Messages []Message      `json:"messages"`
			Plugins  []pluginConfig `json:"plugins"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}

		if payload.Model != "test-model" {
			t.Fatalf("expected model %q, got %q", "test-model", payload.Model)
		}

		if len(payload.Plugins) != 1 {
			t.Fatalf("expected 1 plugin, got %d", len(payload.Plugins))
		}
		if payload.Plugins[0].ID != "web" {
			t.Fatalf("expected web plugin, got %q", payload.Plugins[0].ID)
		}
		if payload.Plugins[0].Engine != "native" {
			t.Fatalf("expected native engine, got %q", payload.Plugins[0].Engine)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello from greg"}}]}`))
	}))
	defer server.Close()

	client := NewTestClient(server.URL, "api-key", "test-model", 2*time.Second, slog.Default())
	client.enableWebSearch = true
	client.webSearchEngine = "native"

	got, err := client.Complete(context.Background(), []Message{{Role: "user", Content: "ping"}})
	if err != nil {
		t.Fatalf("Complete returned error: %v", err)
	}

	if got != "hello from greg" {
		t.Fatalf("expected response %q, got %q", "hello from greg", got)
	}
}

func TestPluginsDisabledByDefault(t *testing.T) {
	t.Parallel()

	client := NewTestClient("https://example.com", "api-key", "test-model", 2*time.Second, slog.Default())

	if got := client.plugins(); got != nil {
		t.Fatalf("expected no plugins, got %#v", got)
	}
}

func TestCompleteReturnsErrorForBadStatus(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
	}))
	defer server.Close()

	client := NewTestClient(server.URL, "api-key", "test-model", 2*time.Second, slog.Default())

	_, err := client.Complete(context.Background(), []Message{{Role: "user", Content: "ping"}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "openrouter returned 400") {
		t.Fatalf("expected bad status error, got %q", err.Error())
	}
}

func TestExtractContentSupportsTextParts(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(`[{"type":"text","text":"hello "},{"type":"text","text":"world"}]`)

	got, err := extractContent(raw)
	if err != nil {
		t.Fatalf("extractContent returned error: %v", err)
	}

	if got != "hello world" {
		t.Fatalf("expected %q, got %q", "hello world", got)
	}
}

func TestChatParsesToolCallsWithNullContent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Tools []ToolDefinition `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != "create_discord_poll" {
			t.Fatalf("expected poll tool definition, got %#v", payload.Tools)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"create_discord_poll","arguments":"{\"question\":\"Lunch?\",\"answers\":[\"Yes\",\"No\"]}"}}]}}]}`))
	}))
	defer server.Close()

	client := NewTestClient(server.URL, "api-key", "test-model", 2*time.Second, slog.Default())

	result, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "make a poll"}}, []ToolDefinition{
		{
			Type: "function",
			Function: ToolFunction{
				Name: "create_discord_poll",
			},
		},
	})
	if err != nil {
		t.Fatalf("Chat returned error: %v", err)
	}

	if result.Content != "" {
		t.Fatalf("expected empty content for tool call response, got %q", result.Content)
	}
	if len(result.ToolCalls) != 1 || result.ToolCalls[0].Function.Name != "create_discord_poll" {
		t.Fatalf("expected parsed poll tool call, got %#v", result.ToolCalls)
	}
}

func TestChatWithModelOverridesDefaultModel(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if payload.Model != "x-ai/grok-4.1" {
			t.Fatalf("expected override model %q, got %q", "x-ai/grok-4.1", payload.Model)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer server.Close()

	client := NewTestClient(server.URL, "api-key", "default-model", 2*time.Second, slog.Default())

	result, err := client.ChatWithModel(context.Background(), "x-ai/grok-4.1", []Message{{Role: "user", Content: "ping"}}, nil)
	if err != nil {
		t.Fatalf("ChatWithModel returned error: %v", err)
	}
	if result.Content != "ok" {
		t.Fatalf("expected response %q, got %q", "ok", result.Content)
	}
}

func TestChatWithModelRetriesTransientTransportError(t *testing.T) {
	t.Parallel()

	attempts := 0
	client := NewTestClient("https://example.com", "api-key", "default-model", 2*time.Second, slog.Default())
	client.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("read tcp 127.0.0.1:1234->127.0.0.1:443: read: connection reset by peer")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok after retry"}}]}`)),
				Header:     make(http.Header),
			}, nil
		}),
		Timeout: 2 * time.Second,
	}

	result, err := client.ChatWithModel(context.Background(), "", []Message{{Role: "user", Content: "ping"}}, nil)
	if err != nil {
		t.Fatalf("ChatWithModel returned error: %v", err)
	}
	if result.Content != "ok after retry" {
		t.Fatalf("expected retried response, got %q", result.Content)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
