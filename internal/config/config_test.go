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
		"OPENROUTER_EMBEDDING_MODEL",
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
	t.Setenv("OPENROUTER_EMBEDDING_MODEL", "openai/text-embedding-3-small")
	t.Setenv("GREG_SYSTEM_PROMPT", "You are greg.")
	_ = os.Unsetenv("OPENROUTER_BASE_URL")
	_ = os.Unsetenv("LOG_LEVEL")
	_ = os.Unsetenv("OPENROUTER_ENABLE_WEB_SEARCH")
	_ = os.Unsetenv("BOT_OWNER_DISCORD_ID")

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

	if cfg.OpenRouterEnableWebSearch {
		t.Fatal("expected web search to be disabled by default for non-grok models")
	}

	if cfg.SQLitePath != "./data/greg.db" {
		t.Fatalf("expected default sqlite path %q, got %q", "./data/greg.db", cfg.SQLitePath)
	}

	if cfg.Version != "dev" {
		t.Fatalf("expected default version %q, got %q", "dev", cfg.Version)
	}

	if cfg.OwnerDiscordID != "" {
		t.Fatalf("expected owner id to be empty by default, got %q", cfg.OwnerDiscordID)
	}
}

func TestLoadEnablesWebSearchForGrokByDefault(t *testing.T) {
	t.Setenv("DISCORD_BOT_TOKEN", "discord-token")
	t.Setenv("OPENROUTER_API_KEY", "openrouter-token")
	t.Setenv("OPENROUTER_MODEL", "x-ai/grok-4.1")
	t.Setenv("OPENROUTER_EMBEDDING_MODEL", "openai/text-embedding-3-small")
	t.Setenv("GREG_SYSTEM_PROMPT", "You are greg.")
	_ = os.Unsetenv("OPENROUTER_ENABLE_WEB_SEARCH")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if !cfg.OpenRouterEnableWebSearch {
		t.Fatal("expected web search to be enabled by default for grok models")
	}
}

func TestLoadAllowsDisablingWebSearchExplicitly(t *testing.T) {
	t.Setenv("DISCORD_BOT_TOKEN", "discord-token")
	t.Setenv("OPENROUTER_API_KEY", "openrouter-token")
	t.Setenv("OPENROUTER_MODEL", "x-ai/grok-4.1")
	t.Setenv("OPENROUTER_EMBEDDING_MODEL", "openai/text-embedding-3-small")
	t.Setenv("GREG_SYSTEM_PROMPT", "You are greg.")
	t.Setenv("OPENROUTER_ENABLE_WEB_SEARCH", "false")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if cfg.OpenRouterEnableWebSearch {
		t.Fatal("expected explicit disable to override model default")
	}
}
