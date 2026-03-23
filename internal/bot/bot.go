package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/bwmarrin/discordgo"

	"greg/internal/config"
	"greg/internal/openrouter"
)

const (
	discordMessageLimit = 2000
	maxReplyChainDepth  = 12
)

type completer interface {
	Complete(ctx context.Context, messages []openrouter.Message) (string, error)
}

type Bot struct {
	session      *discordgo.Session
	client       completer
	logger       *slog.Logger
	systemPrompt string
}

func New(cfg config.Config, client completer, logger *slog.Logger) (*Bot, error) {
	session, err := discordgo.New("Bot " + cfg.DiscordBotToken)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}

	session.Identify.Intents = discordgo.IntentGuildMessages | discordgo.IntentMessageContent | discordgo.IntentGuilds

	b := &Bot{
		session:      session,
		client:       client,
		logger:       logger,
		systemPrompt: cfg.SystemPrompt,
	}

	session.AddHandler(b.onMessageCreate)

	return b, nil
}

func (b *Bot) Start() error {
	return b.session.Open()
}

func (b *Bot) Close(_ context.Context) error {
	return b.session.Close()
}

func (b *Bot) onMessageCreate(s *discordgo.Session, event *discordgo.MessageCreate) {
	botUser := s.State.User
	if !shouldHandleMessage(event, botUser) {
		if botUser == nil {
			b.logger.Warn("discord state user unavailable")
		}
		return
	}

	if err := s.ChannelTyping(event.ChannelID); err != nil {
		b.logger.Debug("send typing indicator", "error", err)
	}

	contextMessages, err := b.buildContextMessages(s, event.Message)
	if err != nil {
		b.logger.Error("build context", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
		if sendErr := b.replyWithError(s, event.Message); sendErr != nil {
			b.logger.Error("reply with error", "channel_id", event.ChannelID, "message_id", event.ID, "error", sendErr)
		}
		return
	}

	response, err := b.client.Complete(context.Background(), contextMessages)
	if err != nil {
		b.logger.Error("complete message", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
		if sendErr := b.replyWithError(s, event.Message); sendErr != nil {
			b.logger.Error("reply with error", "channel_id", event.ChannelID, "message_id", event.ID, "error", sendErr)
		}
		return
	}

	for _, chunk := range splitDiscordMessage(response) {
		if _, err := s.ChannelMessageSendComplex(event.ChannelID, &discordgo.MessageSend{
			Content: chunk,
			Reference: &discordgo.MessageReference{
				MessageID: event.ID,
				ChannelID: event.ChannelID,
				GuildID:   event.GuildID,
			},
			AllowedMentions: &discordgo.MessageAllowedMentions{
				RepliedUser: false,
			},
		}); err != nil {
			b.logger.Error("send response", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			return
		}
	}
}

func (b *Bot) buildContextMessages(s *discordgo.Session, msg *discordgo.Message) ([]openrouter.Message, error) {
	if msg == nil {
		return nil, errors.New("message was nil")
	}

	messages := []openrouter.Message{
		openrouter.TextMessage("system", b.systemPrompt),
	}

	for _, referenced := range resolveReplyChain(s, msg) {
		messages = append(messages, openrouter.PartsMessage("user", formatReferencedMessageParts(referenced)))
	}

	messages = append(messages, openrouter.PartsMessage("user", formatMentionMessageParts(msg)))

	return messages, nil
}

func resolveReferencedMessage(s *discordgo.Session, msg *discordgo.Message) *discordgo.Message {
	if msg == nil || msg.MessageReference == nil {
		return nil
	}
	if msg.ReferencedMessage != nil {
		return msg.ReferencedMessage
	}
	if msg.MessageReference.MessageID == "" {
		return nil
	}

	referenced, err := s.ChannelMessage(msg.ChannelID, msg.MessageReference.MessageID)
	if err != nil {
		return nil
	}
	return referenced
}

func resolveReplyChain(s *discordgo.Session, msg *discordgo.Message) []*discordgo.Message {
	if msg == nil {
		return nil
	}

	var chain []*discordgo.Message
	current := msg
	seen := map[string]struct{}{}
	if current.ID != "" {
		seen[current.ID] = struct{}{}
	}

	for depth := 0; depth < maxReplyChainDepth; depth++ {
		referenced := resolveReferencedMessage(s, current)
		if referenced == nil {
			break
		}
		if referenced.ID != "" {
			if _, exists := seen[referenced.ID]; exists {
				break
			}
			seen[referenced.ID] = struct{}{}
		}
		chain = append(chain, referenced)
		current = referenced
	}

	for left, right := 0, len(chain)-1; left < right; left, right = left+1, right-1 {
		chain[left], chain[right] = chain[right], chain[left]
	}

	return chain
}

func mentionsUser(msg *discordgo.Message, userID string) bool {
	if msg == nil || userID == "" {
		return false
	}

	for _, user := range msg.Mentions {
		if user != nil && user.ID == userID {
			return true
		}
	}

	return false
}

func shouldHandleMessage(event *discordgo.MessageCreate, botUser *discordgo.User) bool {
	if event == nil || event.Author == nil || botUser == nil {
		return false
	}
	if event.Author.Bot {
		return false
	}
	if event.GuildID == "" {
		return false
	}

	return mentionsUser(event.Message, botUser.ID)
}

func formatReferencedMessageParts(msg *discordgo.Message) []openrouter.ContentPart {
	return buildMessageParts("Earlier reply chain message:\n"+renderMessageContext(msg), collectImageURLs(msg))
}

func formatMentionMessageParts(msg *discordgo.Message) []openrouter.ContentPart {
	return buildMessageParts("Mention message:\n"+renderMessageContext(msg), collectImageURLs(msg))
}

func buildMessageParts(text string, imageURLs []string) []openrouter.ContentPart {
	parts := []openrouter.ContentPart{openrouter.TextPart(text)}
	for _, url := range imageURLs {
		parts = append(parts, openrouter.ImageURLPart(url))
	}
	return parts
}

func renderMessageContext(msg *discordgo.Message) string {
	if msg == nil {
		return "(missing message)"
	}

	author := "unknown"
	if msg.Author != nil && msg.Author.Username != "" {
		author = msg.Author.Username
	}

	content := strings.TrimSpace(msg.Content)
	if content == "" {
		content = "(no text content)"
	}

	imageCount := len(collectImageURLs(msg))
	if imageCount > 0 {
		return fmt.Sprintf("Author: %s\nContent: %s\nImages: %d attached below", author, content, imageCount)
	}

	return fmt.Sprintf("Author: %s\nContent: %s", author, content)
}

func collectImageURLs(msg *discordgo.Message) []string {
	if msg == nil {
		return nil
	}

	var urls []string
	seen := map[string]struct{}{}
	add := func(url string) {
		url = strings.TrimSpace(url)
		if url == "" {
			return
		}
		if _, exists := seen[url]; exists {
			return
		}
		seen[url] = struct{}{}
		urls = append(urls, url)
	}

	for _, attachment := range msg.Attachments {
		if attachment != nil && isImageAttachment(attachment) {
			add(attachment.URL)
		}
	}

	for _, embed := range msg.Embeds {
		if embed == nil {
			continue
		}
		if embed.Image != nil {
			add(embed.Image.URL)
		}
		if embed.Thumbnail != nil {
			add(embed.Thumbnail.URL)
		}
	}

	return urls
}

func isImageAttachment(attachment *discordgo.MessageAttachment) bool {
	if attachment == nil {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(attachment.ContentType)), "image/") {
		return true
	}

	switch strings.ToLower(filepath.Ext(attachment.Filename)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg":
		return true
	default:
		return false
	}
}

func splitDiscordMessage(content string) []string {
	content = strings.TrimSpace(content)
	if content == "" {
		return []string{"(empty response)"}
	}

	if len(content) <= discordMessageLimit {
		return []string{content}
	}

	var chunks []string
	remaining := content
	for len(remaining) > discordMessageLimit {
		cut := strings.LastIndex(remaining[:discordMessageLimit], "\n")
		if cut == -1 || cut < discordMessageLimit/2 {
			cut = discordMessageLimit
		}
		chunks = append(chunks, strings.TrimSpace(remaining[:cut]))
		remaining = strings.TrimSpace(remaining[cut:])
	}
	if remaining != "" {
		chunks = append(chunks, remaining)
	}

	return chunks
}

func (b *Bot) replyWithError(s *discordgo.Session, msg *discordgo.Message) error {
	_, err := s.ChannelMessageSendComplex(msg.ChannelID, &discordgo.MessageSend{
		Content: "I couldn't reach my model right now. Try again in a moment.",
		Reference: &discordgo.MessageReference{
			MessageID: msg.ID,
			ChannelID: msg.ChannelID,
			GuildID:   msg.GuildID,
		},
		AllowedMentions: &discordgo.MessageAllowedMentions{
			RepliedUser: false,
		},
	})
	return err
}
