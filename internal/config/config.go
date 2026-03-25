package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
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
	OpenRouterEmbeddingModel  string
	SystemPrompt              string
	Version                   string
	OwnerDiscordID            string
	OpenRouterBaseURL         string
	OpenRouterEnableWebSearch bool
	OpenRouterWebSearchEngine string
	SQLitePath                string
	RAGTopK                   int
	RAGChunkSizeChars         int
	RAGChunkOverlapChars      int
	PDFMaxBytes               int64
	LogLevel                  slog.Level
	RequestTimeout            time.Duration
	ShutdownTimeout           time.Duration
}

func Load() (Config, error) {
	cfg := Config{
		DiscordBotToken:           strings.TrimSpace(os.Getenv("DISCORD_BOT_TOKEN")),
		OpenRouterAPIKey:          strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")),
		OpenRouterModel:           strings.TrimSpace(os.Getenv("OPENROUTER_MODEL")),
		OpenRouterEmbeddingModel:  strings.TrimSpace(os.Getenv("OPENROUTER_EMBEDDING_MODEL")),
		SystemPrompt:              strings.TrimSpace(os.Getenv("GREG_SYSTEM_PROMPT")),
		Version:                   valueOrDefault("VERSION", "dev"),
		OwnerDiscordID:            valueOrDefault("BOT_OWNER_DISCORD_ID", "138701123564339201"),
		OpenRouterBaseURL:         valueOrDefault("OPENROUTER_BASE_URL", defaultOpenRouterBaseURL),
		OpenRouterEnableWebSearch: parseWebSearchDefault(os.Getenv("OPENROUTER_ENABLE_WEB_SEARCH"), os.Getenv("OPENROUTER_MODEL")),
		OpenRouterWebSearchEngine: valueOrDefault("OPENROUTER_WEB_SEARCH_ENGINE", "native"),
		SQLitePath:                valueOrDefault("SQLITE_PATH", "./data/greg.db"),
		RAGTopK:                   valueOrDefaultInt("RAG_TOP_K", 6),
		RAGChunkSizeChars:         valueOrDefaultInt("RAG_CHUNK_SIZE_CHARS", 1200),
		RAGChunkOverlapChars:      valueOrDefaultInt("RAG_CHUNK_OVERLAP_CHARS", 200),
		PDFMaxBytes:               valueOrDefaultInt64("PDF_MAX_BYTES", 20*1024*1024),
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
	if cfg.OpenRouterEmbeddingModel == "" {
		missing = append(missing, "OPENROUTER_EMBEDDING_MODEL")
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

func valueOrDefaultInt(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}

	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}

	return parsed
}

func valueOrDefaultInt64(key string, fallback int64) int64 {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}

	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return fallback
	}

	return parsed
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
