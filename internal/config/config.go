package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

const (
	defaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	defaultRequestTimeout    = 45 * time.Second
	defaultShutdownTimeout   = 10 * time.Second
)

var errMissingEnvironment = errors.New("missing required environment variables")

type Config struct {
	DiscordBotToken           string
	OpenRouterAPIKey          string
	OpenRouterModel           string
	SystemPrompt              string
	OpenRouterBaseURL         string
	OpenRouterEnableWebSearch bool
	OpenRouterWebSearchEngine string
	LogLevel                  slog.Level
	RequestTimeout            time.Duration
	ShutdownTimeout           time.Duration
}

func Load() (Config, error) {
	cfg := Config{
		DiscordBotToken:           strings.TrimSpace(os.Getenv("DISCORD_BOT_TOKEN")),
		OpenRouterAPIKey:          strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")),
		OpenRouterModel:           strings.TrimSpace(os.Getenv("OPENROUTER_MODEL")),
		SystemPrompt:              strings.TrimSpace(os.Getenv("GREG_SYSTEM_PROMPT")),
		OpenRouterBaseURL:         valueOrDefault("OPENROUTER_BASE_URL", defaultOpenRouterBaseURL),
		OpenRouterEnableWebSearch: parseWebSearchDefault(os.Getenv("OPENROUTER_ENABLE_WEB_SEARCH"), os.Getenv("OPENROUTER_MODEL")),
		OpenRouterWebSearchEngine: valueOrDefault("OPENROUTER_WEB_SEARCH_ENGINE", "native"),
		LogLevel:                  parseLogLevel(os.Getenv("LOG_LEVEL")),
		RequestTimeout:            defaultRequestTimeout,
		ShutdownTimeout:           defaultShutdownTimeout,
	}

	var missing []string
	if cfg.DiscordBotToken == "" {
		missing = append(missing, "DISCORD_BOT_TOKEN")
	}
	if cfg.OpenRouterAPIKey == "" {
		missing = append(missing, "OPENROUTER_API_KEY")
	}
	if cfg.OpenRouterModel == "" {
		missing = append(missing, "OPENROUTER_MODEL")
	}
	if cfg.SystemPrompt == "" {
		missing = append(missing, "GREG_SYSTEM_PROMPT")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("%w: %s", errMissingEnvironment, strings.Join(missing, ", "))
	}

	return cfg, nil
}

func valueOrDefault(key, fallback string) string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	return value
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func parseWebSearchDefault(raw, model string) bool {
	value := strings.TrimSpace(strings.ToLower(raw))
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}

	model = strings.TrimSpace(strings.ToLower(model))
	return strings.HasPrefix(model, "x-ai/grok-")
}
