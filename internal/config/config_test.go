package config

import (
	"log/slog"
	"os"
	"strings"
	"testing"
)

func TestLoadRequiresExpectedEnvironmentVariables(t *testing.T) {
	t.Setenv("DISCORD_BOT_TOKEN", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("OPENROUTER_MODEL", "")
	t.Setenv("GREG_SYSTEM_PROMPT", "")

	_, err := Load()
	if err == nil {
		t.Fatal("expected an error for missing environment variables")
	}

	for _, key := range []string{
		"DISCORD_BOT_TOKEN",
		"OPENROUTER_API_KEY",
		"OPENROUTER_MODEL",
		"GREG_SYSTEM_PROMPT",
	} {
		if !strings.Contains(err.Error(), key) {
			t.Fatalf("expected error to mention %s, got %q", key, err.Error())
		}
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	t.Setenv("DISCORD_BOT_TOKEN", "discord-token")
	t.Setenv("OPENROUTER_API_KEY", "openrouter-token")
	t.Setenv("OPENROUTER_MODEL", "openai/gpt-4o-mini")
	t.Setenv("GREG_SYSTEM_PROMPT", "You are greg.")
	_ = os.Unsetenv("OPENROUTER_BASE_URL")
	_ = os.Unsetenv("LOG_LEVEL")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if cfg.OpenRouterBaseURL != defaultOpenRouterBaseURL {
		t.Fatalf("expected default base URL %q, got %q", defaultOpenRouterBaseURL, cfg.OpenRouterBaseURL)
	}

	if cfg.LogLevel != slog.LevelInfo {
		t.Fatalf("expected default log level %v, got %v", slog.LevelInfo, cfg.LogLevel)
	}
}
