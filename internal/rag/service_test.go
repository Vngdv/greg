package rag

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"log/slog"

	"greg/internal/config"
)

type fakeEmbedder struct{}

func (fakeEmbedder) EmbedTexts(_ context.Context, inputs []string) ([][]float64, error) {
	vectors := make([][]float64, 0, len(inputs))
	for _, input := range inputs {
		lower := strings.ToLower(input)
		switch {
		case strings.Contains(lower, "blue"):
			vectors = append(vectors, []float64{1, 0, 0})
		case strings.Contains(lower, "price"):
			vectors = append(vectors, []float64{0, 1, 0})
		default:
			vectors = append(vectors, []float64{0, 0, 1})
		}
	}
	return vectors, nil
}

func TestParseMemoryDecision(t *testing.T) {
	t.Parallel()

	decision, err := parseMemoryDecision("```json\n{\"should_store\":true,\"memory_text\":\"User prefers UTC\",\"reason\":\"durable preference\"}\n```")
	if err != nil {
		t.Fatalf("parseMemoryDecision returned error: %v", err)
	}
	if !decision.ShouldStore {
		t.Fatal("expected should_store=true")
	}
	if decision.MemoryText != "User prefers UTC" {
		t.Fatalf("unexpected memory text %q", decision.MemoryText)
	}
}

func TestChunkText(t *testing.T) {
	t.Parallel()

	chunks := chunkText("abcdefghijklmnopqrstuvwxyz", 10, 2)
	if len(chunks) < 3 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	if chunks[0] != "abcdefghij" {
		t.Fatalf("unexpected first chunk %q", chunks[0])
	}
}

func TestSaveExplicitMemoryAndRetrievePrompt(t *testing.T) {
	t.Parallel()

	cfg := config.Config{
		SQLitePath:           filepath.Join(t.TempDir(), "greg.db"),
		RAGTopK:              6,
		RAGChunkSizeChars:    1200,
		RAGChunkOverlapChars: 200,
		PDFMaxBytes:          1024 * 1024,
	}

	service, err := NewService(cfg, fakeEmbedder{}, nil, slog.Default())
	if err != nil {
		t.Fatalf("NewService returned error: %v", err)
	}
	defer service.Close()

	ctx := context.Background()
	if err := service.SaveExplicitMemory(ctx, "guild-1", "user-1", "msg-1", "User's favorite color is blue."); err != nil {
		t.Fatalf("SaveExplicitMemory returned error: %v", err)
	}

	prompt, err := service.RetrievePrompt(ctx, "guild-1", "What color does the user like?")
	if err != nil {
		t.Fatalf("RetrievePrompt returned error: %v", err)
	}
	if !strings.Contains(prompt, "favorite color is blue") {
		t.Fatalf("expected retrieved memory in prompt, got %q", prompt)
	}
	if !strings.Contains(prompt, "EXPLICIT_MEMORY") {
		t.Fatalf("expected explicit memory marker, got %q", prompt)
	}
}

func TestPersonaLifecycle(t *testing.T) {
	t.Parallel()

	cfg := config.Config{
		SQLitePath:           filepath.Join(t.TempDir(), "greg.db"),
		RAGTopK:              6,
		RAGChunkSizeChars:    1200,
		RAGChunkOverlapChars: 200,
		PDFMaxBytes:          1024 * 1024,
	}

	service, err := NewService(cfg, fakeEmbedder{}, nil, slog.Default())
	if err != nil {
		t.Fatalf("NewService returned error: %v", err)
	}
	defer service.Close()

	ctx := context.Background()

	persona, created, err := service.SavePersona(ctx, "guild-1", "Support", "You are a support-focused greg.", "x-ai/grok-4.1")
	if err != nil {
		t.Fatalf("SavePersona returned error: %v", err)
	}
	if !created {
		t.Fatal("expected persona to be created")
	}
	if persona.Model != "x-ai/grok-4.1" {
		t.Fatalf("expected persona model override, got %q", persona.Model)
	}

	persona, err = service.UpdatePersonaPrompt(ctx, "guild-1", persona.ID, "You are an updated support-focused greg.", "openai/gpt-5.4")
	if err != nil {
		t.Fatalf("UpdatePersonaPrompt returned error: %v", err)
	}
	if !strings.Contains(persona.Prompt, "updated") {
		t.Fatalf("expected updated prompt, got %q", persona.Prompt)
	}
	if persona.Model != "openai/gpt-5.4" {
		t.Fatalf("expected updated persona model, got %q", persona.Model)
	}

	persona, err = service.SetActivePersona(ctx, "guild-1", "support")
	if err != nil {
		t.Fatalf("SetActivePersona returned error: %v", err)
	}
	if !persona.IsActive {
		t.Fatal("expected active persona to be marked active")
	}

	prompt, activePersona, err := service.ResolvePersonaPrompt(ctx, "guild-1", "fallback")
	if err != nil {
		t.Fatalf("ResolvePersonaPrompt returned error: %v", err)
	}
	if activePersona == nil || activePersona.Name != "Support" {
		t.Fatalf("expected active persona Support, got %#v", activePersona)
	}
	if !strings.Contains(prompt, "updated support-focused") {
		t.Fatalf("expected active persona prompt, got %q", prompt)
	}
	if activePersona.Model != "openai/gpt-5.4" {
		t.Fatalf("expected active persona model override, got %q", activePersona.Model)
	}

	if err := service.ResetActivePersona(ctx, "guild-1"); err != nil {
		t.Fatalf("ResetActivePersona returned error: %v", err)
	}

	prompt, activePersona, err = service.ResolvePersonaPrompt(ctx, "guild-1", "fallback")
	if err != nil {
		t.Fatalf("ResolvePersonaPrompt after reset returned error: %v", err)
	}
	if activePersona != nil {
		t.Fatalf("expected no active persona after reset, got %#v", activePersona)
	}
	if prompt != "fallback" {
		t.Fatalf("expected fallback prompt after reset, got %q", prompt)
	}
}
