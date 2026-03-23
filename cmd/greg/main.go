package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"greg/internal/bot"
	"greg/internal/config"
	"greg/internal/openrouter"
	"greg/internal/rag"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))

	client := openrouter.NewClient(cfg, logger)

	ragService, err := rag.NewService(cfg, client, client, logger)
	if err != nil {
		logger.Error("create rag service", "error", err)
		os.Exit(1)
	}

	discordBot, err := bot.New(cfg, client, ragService, logger)
	if err != nil {
		logger.Error("create discord bot", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := discordBot.Start(); err != nil {
		logger.Error("start discord bot", "error", err)
		os.Exit(1)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()

		if err := discordBot.Close(shutdownCtx); err != nil {
			logger.Error("close discord bot", "error", err)
		}
		if err := ragService.Close(); err != nil {
			logger.Error("close rag service", "error", err)
		}
	}()

	logger.Info("greg is online")
	<-ctx.Done()
	logger.Info("shutdown signal received")
}
