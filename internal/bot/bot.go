package bot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"

	"greg/internal/config"
	"greg/internal/openrouter"
	"greg/internal/rag"
)

const (
	discordMessageLimit = 2000
	maxReplyChainDepth  = 12
	maxGuildEmojis      = 100
	commandRemember     = "remember"
	commandIndexPDF     = "index this pdf"
	maxSendAttempts     = 3
)

type completer interface {
	Complete(ctx context.Context, messages []openrouter.Message) (string, error)
	CompleteWithModel(ctx context.Context, model string, messages []openrouter.Message) (string, error)
	Chat(ctx context.Context, messages []openrouter.Message, tools []openrouter.ToolDefinition) (openrouter.ChatResult, error)
	ChatWithModel(ctx context.Context, model string, messages []openrouter.Message, tools []openrouter.ToolDefinition) (openrouter.ChatResult, error)
}

type pollSender interface {
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
}

type memoryStore interface {
	RetrievePrompt(ctx context.Context, guildID, query string) (string, error)
	SaveExplicitMemory(ctx context.Context, guildID, userID, messageID, content string) error
	MaybeStoreConversationMemory(ctx context.Context, guildID, userID, messageID, userText, botReply string) error
	IngestPDF(ctx context.Context, guildID, userID, messageID, title, sourceURL string) (rag.IngestResult, error)
	ResolvePersonaPrompt(ctx context.Context, guildID, fallbackPrompt string) (string, *rag.Persona, error)
	ListPersonas(ctx context.Context, guildID string) ([]rag.Persona, error)
	SavePersona(ctx context.Context, guildID, name, prompt, model string) (rag.Persona, bool, error)
	UpdatePersonaPrompt(ctx context.Context, guildID string, personaID int64, prompt, model string) (rag.Persona, error)
	SetActivePersona(ctx context.Context, guildID, name string) (rag.Persona, error)
	ResetActivePersona(ctx context.Context, guildID string) error
	GuildDataSummary(ctx context.Context, guildID string) (rag.GuildDataSummary, error)
	ListStoredMemories(ctx context.Context, guildID string, offset, limit int) ([]rag.StoredMemory, int, error)
	ListStoredDocuments(ctx context.Context, guildID string, offset, limit int) ([]rag.StoredDocument, int, error)
}

type commandInfo struct {
	remember     bool
	indexPDF     bool
	rememberText string
	queryText    string
}

type messageHandlingDecision struct {
	handle         bool
	reason         string
	directMention  bool
	botRoleMention bool
}

type Bot struct {
	session      *discordgo.Session
	client       completer
	memory       memoryStore
	logger       *slog.Logger
	systemPrompt string
	model        string
	version      string
	ownerID      string
	startedAt    time.Time
	pollSender   pollSender
}

func New(cfg config.Config, client completer, memory memoryStore, logger *slog.Logger) (*Bot, error) {
	session, err := discordgo.New("Bot " + cfg.DiscordBotToken)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}

	session.Identify.Intents = discordgo.IntentGuildMessages | discordgo.IntentMessageContent | discordgo.IntentGuilds

	b := &Bot{
		session:      session,
		client:       client,
		memory:       memory,
		logger:       logger,
		systemPrompt: cfg.SystemPrompt,
		model:        cfg.OpenRouterModel,
		version:      cfg.Version,
		ownerID:      cfg.OwnerDiscordID,
		pollSender:   session,
	}

	session.AddHandler(b.onMessageCreate)
	session.AddHandler(b.onInteractionCreate)

	return b, nil
}

func (b *Bot) Start() error {
	if err := b.session.Open(); err != nil {
		return err
	}
	b.startedAt = time.Now().UTC()
	if err := b.registerCommands(); err != nil {
		_ = b.session.Close()
		return err
	}
	return nil
}

func (b *Bot) Close(_ context.Context) error {
	return b.session.Close()
}

func (b *Bot) onMessageCreate(s *discordgo.Session, event *discordgo.MessageCreate) {
	botUser := s.State.User
	decision := evaluateMessageHandling(s, event, botUser)
	if !decision.handle {
		b.logIgnoredMessage(event, decision)
		return
	}

	b.logger.Info("handling discord message",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"message_id", event.ID,
		"author_id", authorID(event.Message),
		"direct_mention", decision.directMention,
		"bot_role_mention", decision.botRoleMention,
		"content_preview", previewForLog(event.Message.Content),
	)

	if err := s.ChannelTyping(event.ChannelID); err != nil {
		b.logger.Debug("send typing indicator", "error", err)
	}

	command := parseCommand(event.Message.Content)
	b.logger.Debug("parsed message command",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"message_id", event.ID,
		"remember", command.remember,
		"index_pdf", command.indexPDF,
		"query_preview", previewForLog(command.queryText),
		"remember_preview", previewForLog(command.rememberText),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var notes []string
	var responsePrefix string

	if command.remember {
		rememberText := command.rememberText
		if rememberText == "" && event.Message.ReferencedMessage != nil {
			rememberText = renderMessageContext(s, event.Message.ReferencedMessage)
		}
		if rememberText == "" {
			if err := b.replyPlain(s, event.Message, "Tell me what to remember after `remember`, or reply to a message and say `remember`."); err != nil {
				b.logger.Error("reply remember usage", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			}
			return
		}
		if err := b.memory.SaveExplicitMemory(ctx, event.GuildID, event.Author.ID, event.ID, rememberText); err != nil {
			b.logger.Error("save explicit memory", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			if sendErr := b.replyWithError(s, event.Message); sendErr != nil {
				b.logger.Error("reply with error", "channel_id", event.ChannelID, "message_id", event.ID, "error", sendErr)
			}
			return
		}
		b.logger.Info("saved explicit memory",
			"guild_id", event.GuildID,
			"channel_id", event.ChannelID,
			"message_id", event.ID,
			"author_id", event.Author.ID,
			"content_preview", previewForLog(rememberText),
		)
		notes = append(notes, "Saved that to long-term memory.")
	}

	if command.indexPDF {
		ingestNotes, err := b.ingestMessagePDFs(ctx, event.Message)
		if err != nil {
			b.logger.Error("ingest pdf", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			if err := b.replyPlain(s, event.Message, "I couldn't index that PDF. Make sure the message has a text-extractable PDF attachment."); err != nil {
				b.logger.Error("reply pdf error", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			}
			return
		}
		if len(ingestNotes) == 0 {
			if err := b.replyPlain(s, event.Message, "Attach a PDF and say `index this pdf` to add it to the server knowledge base."); err != nil {
				b.logger.Error("reply pdf usage", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			}
			return
		}
		b.logger.Info("indexed pdf attachments",
			"guild_id", event.GuildID,
			"channel_id", event.ChannelID,
			"message_id", event.ID,
			"attachment_count", len(event.Message.Attachments),
			"notes", strings.Join(ingestNotes, " | "),
		)
		notes = append(notes, ingestNotes...)
	}

	responsePrefix = strings.Join(notes, "\n")

	queryText := buildRetrievalQuery(resolveReplyChain(s, event.Message), event.Message, command.queryText)
	retrievedPrompt, err := b.memory.RetrievePrompt(ctx, event.GuildID, queryText)
	if err != nil {
		b.logger.Error("retrieve rag prompt", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
	} else {
		b.logger.Debug("retrieved rag context",
			"guild_id", event.GuildID,
			"channel_id", event.ChannelID,
			"message_id", event.ID,
			"query_preview", previewForLog(queryText),
			"retrieved", strings.TrimSpace(retrievedPrompt) != "",
			"retrieved_preview", previewForLog(retrievedPrompt),
		)
	}

	if responsePrefix != "" && strings.TrimSpace(command.queryText) == "" && !shouldAnswerWithModel(event.Message, command) {
		b.logger.Info("replying with command acknowledgement only",
			"guild_id", event.GuildID,
			"channel_id", event.ChannelID,
			"message_id", event.ID,
			"response_preview", previewForLog(responsePrefix),
		)
		if err := b.replyPlain(s, event.Message, responsePrefix); err != nil {
			b.logger.Error("reply command ack", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
		}
		return
	}

	systemPrompt, effectiveModel, _, err := b.resolvePersonaConfig(ctx, event.GuildID)
	if err != nil {
		b.logger.Error("resolve persona config", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
		if sendErr := b.replyWithError(s, event.Message); sendErr != nil {
			b.logger.Error("reply with error", "channel_id", event.ChannelID, "message_id", event.ID, "error", sendErr)
		}
		return
	}
	b.logger.Debug("resolved persona config",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"message_id", event.ID,
		"model", effectiveModel,
		"system_prompt_preview", previewForLog(systemPrompt),
	)

	contextMessages, err := b.buildContextMessages(s, event.Message, systemPrompt, retrievedPrompt)
	if err != nil {
		b.logger.Error("build context", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
		if sendErr := b.replyWithError(s, event.Message); sendErr != nil {
			b.logger.Error("reply with error", "channel_id", event.ChannelID, "message_id", event.ID, "error", sendErr)
		}
		return
	}
	b.logger.Debug("built model context",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"message_id", event.ID,
		"message_count", len(contextMessages),
	)

	response, err := b.completeConversationWithTools(ctx, effectiveModel, event.Message, contextMessages)
	if err != nil {
		b.logger.Error("complete message", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
		if sendErr := b.replyWithError(s, event.Message); sendErr != nil {
			b.logger.Error("reply with error", "channel_id", event.ChannelID, "message_id", event.ID, "error", sendErr)
		}
		return
	}

	response = strings.TrimSpace(response)
	if responsePrefix != "" {
		response = strings.TrimSpace(responsePrefix + "\n\n" + response)
	}
	b.logger.Info("model completed discord message",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"message_id", event.ID,
		"model", effectiveModel,
		"response_preview", previewForLog(response),
	)

	chunks := splitDiscordMessage(response)
	for _, chunk := range chunks {
		if _, err := b.sendDiscordMessage(s, event.ChannelID, &discordgo.MessageSend{
			Content: chunk,
			Reference: &discordgo.MessageReference{
				MessageID: event.ID,
				ChannelID: event.ChannelID,
				GuildID:   event.GuildID,
			},
			AllowedMentions: &discordgo.MessageAllowedMentions{
				RepliedUser: false,
			},
		}, "send response", "guild_id", event.GuildID, "channel_id", event.ChannelID, "message_id", event.ID); err != nil {
			b.logger.Error("send response", "channel_id", event.ChannelID, "message_id", event.ID, "error", err)
			return
		}
	}
	b.logger.Info("sent discord response",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"message_id", event.ID,
		"chunk_count", len(chunks),
	)

	if !command.remember && queryText != "" {
		go b.maybeStoreConversationMemory(event.Message, queryText, response)
	}
}

func (b *Bot) resolvePersonaConfig(ctx context.Context, guildID string) (string, string, *rag.Persona, error) {
	systemPrompt := b.systemPrompt
	model := b.model

	if b.memory == nil {
		return systemPrompt, model, nil, nil
	}

	resolvedPrompt, persona, err := b.memory.ResolvePersonaPrompt(ctx, guildID, b.systemPrompt)
	if err != nil {
		return systemPrompt, model, nil, fmt.Errorf("resolve persona prompt: %w", err)
	}
	systemPrompt = resolvedPrompt

	if persona != nil {
		if strings.TrimSpace(persona.Model) != "" {
			model = persona.Model
		}
	}

	return systemPrompt, model, persona, nil
}

func (b *Bot) buildContextMessages(s *discordgo.Session, msg *discordgo.Message, systemPrompt, retrievedPrompt string) ([]openrouter.Message, error) {
	if msg == nil {
		return nil, errors.New("message was nil")
	}

	messages := []openrouter.Message{
		openrouter.TextMessage("system", systemPrompt),
	}

	if strings.TrimSpace(retrievedPrompt) != "" {
		messages = append(messages, openrouter.TextMessage("system", retrievedPrompt))
	}

	messages = append(messages, openrouter.TextMessage("system", "When directly addressing a Discord user, prefer the provided author mention token exactly as written instead of guessing from the username or nickname."))

	if guildEmojiMessage, ok := buildGuildEmojiContextMessage(s, msg.GuildID); ok {
		messages = append(messages, guildEmojiMessage)
	}

	for _, referenced := range resolveReplyChain(s, msg) {
		messages = append(messages, openrouter.PartsMessage("user", formatReferencedMessageParts(s, referenced)))
	}

	messages = append(messages, openrouter.PartsMessage("user", formatMentionMessageParts(s, msg)))

	return messages, nil
}

func (b *Bot) ingestMessagePDFs(ctx context.Context, msg *discordgo.Message) ([]string, error) {
	if msg == nil {
		return nil, nil
	}

	var notes []string
	for _, attachment := range msg.Attachments {
		if !isPDFAttachment(attachment) {
			continue
		}

		result, err := b.memory.IngestPDF(ctx, msg.GuildID, authorID(msg), msg.ID, attachment.Filename, attachment.URL)
		if err != nil {
			return nil, err
		}
		if result.AlreadyExists {
			notes = append(notes, fmt.Sprintf("`%s` was already indexed.", result.Title))
			continue
		}
		notes = append(notes, fmt.Sprintf("Indexed `%s` into %d chunks.", result.Title, result.ChunkCount))
	}

	return notes, nil
}

func (b *Bot) maybeStoreConversationMemory(msg *discordgo.Message, queryText, response string) {
	if msg == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := b.memory.MaybeStoreConversationMemory(ctx, msg.GuildID, authorID(msg), msg.ID, queryText, response); err != nil {
		b.logger.Debug("auto memory skipped", "message_id", msg.ID, "error", err)
		return
	}
	b.logger.Debug("auto memory processing completed",
		"guild_id", msg.GuildID,
		"channel_id", msg.ChannelID,
		"message_id", msg.ID,
	)
}

func buildRetrievalQuery(chain []*discordgo.Message, msg *discordgo.Message, override string) string {
	if override = strings.TrimSpace(override); override != "" {
		return override
	}

	var parts []string
	for _, item := range chain {
		if item == nil {
			continue
		}
		if text := strings.TrimSpace(item.Content); text != "" {
			parts = append(parts, text)
		}
	}
	if msg != nil {
		if text := strings.TrimSpace(msg.Content); text != "" {
			parts = append(parts, text)
		}
	}

	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func parseCommand(content string) commandInfo {
	clean := strings.TrimSpace(stripLeadingMentionTokens(content))
	lower := strings.ToLower(clean)

	switch {
	case strings.HasPrefix(lower, commandIndexPDF):
		return commandInfo{
			indexPDF:  true,
			queryText: strings.TrimSpace(clean[len(commandIndexPDF):]),
		}
	case strings.HasPrefix(lower, commandRemember):
		return commandInfo{
			remember:     true,
			rememberText: strings.TrimSpace(clean[len(commandRemember):]),
		}
	default:
		return commandInfo{}
	}
}

func shouldAnswerWithModel(msg *discordgo.Message, command commandInfo) bool {
	if strings.TrimSpace(command.queryText) != "" {
		return true
	}

	if !command.indexPDF {
		return false
	}

	return strings.TrimSpace(stripLeadingMentionTokens(msg.Content)) != commandIndexPDF
}

func stripLeadingMentionTokens(content string) string {
	content = strings.TrimSpace(content)
	for strings.HasPrefix(content, "<@") {
		end := strings.Index(content, ">")
		if end == -1 {
			break
		}
		content = strings.TrimSpace(content[end+1:])
	}
	return content
}

func authorID(msg *discordgo.Message) string {
	if msg == nil || msg.Author == nil {
		return ""
	}
	return msg.Author.ID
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

func resolveGuild(s *discordgo.Session, guildID string) *discordgo.Guild {
	if s == nil || guildID == "" {
		return nil
	}

	if s.State != nil {
		if guild, err := s.State.Guild(guildID); err == nil && guild != nil {
			return guild
		}
	}

	if s.Client == nil || s.Ratelimiter == nil {
		return nil
	}

	guild, err := s.Guild(guildID)
	if err != nil || guild == nil {
		return nil
	}

	return guild
}

func resolveGuildMember(s *discordgo.Session, guildID, userID string) *discordgo.Member {
	if s == nil || guildID == "" || userID == "" {
		return nil
	}

	if s.State != nil {
		if member, err := s.State.Member(guildID, userID); err == nil && member != nil {
			return member
		}
	}

	if s.Client == nil || s.Ratelimiter == nil {
		return nil
	}

	member, err := s.GuildMember(guildID, userID)
	if err != nil || member == nil {
		return nil
	}

	return member
}

func buildGuildEmojiContextMessage(s *discordgo.Session, guildID string) (openrouter.Message, bool) {
	emojis := resolveGuildEmojis(s, guildID)
	if len(emojis) == 0 {
		return openrouter.Message{}, false
	}

	return openrouter.TextMessage("system", formatGuildEmojiContext(emojis)), true
}

func resolveGuildEmojis(s *discordgo.Session, guildID string) []*discordgo.Emoji {
	guild := resolveGuild(s, guildID)
	if guild == nil {
		return nil
	}
	return guild.Emojis
}

func formatGuildEmojiContext(emojis []*discordgo.Emoji) string {
	if len(emojis) == 0 {
		return ""
	}

	sorted := append([]*discordgo.Emoji(nil), emojis...)
	sort.Slice(sorted, func(i, j int) bool {
		left := ""
		right := ""
		if sorted[i] != nil {
			left = strings.ToLower(sorted[i].Name)
		}
		if sorted[j] != nil {
			right = strings.ToLower(sorted[j].Name)
		}
		return left < right
	})

	var builder strings.Builder
	builder.WriteString("Server custom emojis available for this reply. Use the exact Discord emoji token when it fits naturally:\n")

	count := 0
	for _, emoji := range sorted {
		if emoji == nil || emoji.ID == "" || strings.TrimSpace(emoji.Name) == "" {
			continue
		}
		if count >= maxGuildEmojis {
			builder.WriteString("- (truncated; more custom emojis exist in this server)\n")
			break
		}
		builder.WriteString("- ")
		builder.WriteString(emoji.Name)
		builder.WriteString(" => ")
		builder.WriteString(renderEmojiToken(emoji))
		builder.WriteByte('\n')
		count++
	}

	if count == 0 {
		return ""
	}

	builder.WriteString("Do not invent custom emoji IDs. If none of these fit, reply without a custom emoji.")
	return strings.TrimSpace(builder.String())
}

func renderEmojiToken(emoji *discordgo.Emoji) string {
	if emoji == nil {
		return ""
	}
	prefix := ":"
	if emoji.Animated {
		prefix = "a:"
	}
	return "<" + prefix + emoji.Name + ":" + emoji.ID + ">"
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

func shouldHandleMessage(s *discordgo.Session, event *discordgo.MessageCreate, botUser *discordgo.User) bool {
	return evaluateMessageHandling(s, event, botUser).handle
}

func evaluateMessageHandling(s *discordgo.Session, event *discordgo.MessageCreate, botUser *discordgo.User) messageHandlingDecision {
	if event == nil || event.Author == nil || botUser == nil || event.Message == nil {
		reason := "missing event, message author, or bot user state"
		if botUser == nil {
			reason = "discord state user unavailable"
		}
		return messageHandlingDecision{reason: reason}
	}
	if event.Author.Bot {
		return messageHandlingDecision{reason: "message author is a bot"}
	}
	if event.GuildID == "" {
		return messageHandlingDecision{reason: "message is outside a guild"}
	}

	directMention := mentionsUser(event.Message, botUser.ID)
	botRoleMention := mentionsBotRole(s, event.Message, botUser.ID)
	if directMention || botRoleMention {
		return messageHandlingDecision{
			handle:         true,
			reason:         "message explicitly mentioned the bot",
			directMention:  directMention,
			botRoleMention: botRoleMention,
		}
	}

	return messageHandlingDecision{
		reason:         "message did not mention the bot directly or via its managed role",
		directMention:  directMention,
		botRoleMention: botRoleMention,
	}
}

func mentionsBotRole(s *discordgo.Session, msg *discordgo.Message, botUserID string) bool {
	if msg == nil || botUserID == "" || len(msg.MentionRoles) == 0 {
		return false
	}

	roleIDs := resolveBotRoleIDs(s, msg.GuildID, botUserID)
	if len(roleIDs) == 0 {
		return false
	}

	mentioned := make(map[string]struct{}, len(msg.MentionRoles))
	for _, roleID := range msg.MentionRoles {
		if roleID != "" {
			mentioned[roleID] = struct{}{}
		}
	}

	for _, roleID := range roleIDs {
		if _, ok := mentioned[roleID]; ok {
			return true
		}
	}

	return false
}

func resolveBotRoleIDs(s *discordgo.Session, guildID, botUserID string) []string {
	guild := resolveGuild(s, guildID)
	member := resolveGuildMember(s, guildID, botUserID)
	if guild == nil || member == nil || len(member.Roles) == 0 {
		return nil
	}

	roleByID := make(map[string]*discordgo.Role, len(guild.Roles))
	for _, role := range guild.Roles {
		if role != nil && role.ID != "" {
			roleByID[role.ID] = role
		}
	}

	var botRoleIDs []string
	for _, roleID := range member.Roles {
		if role, ok := roleByID[roleID]; ok && role.Managed {
			botRoleIDs = append(botRoleIDs, roleID)
		}
	}

	return botRoleIDs
}

func formatReferencedMessageParts(s *discordgo.Session, msg *discordgo.Message) []openrouter.ContentPart {
	return buildMessageParts("Earlier reply chain message:\n"+renderMessageContext(s, msg), collectImageURLs(msg))
}

func formatMentionMessageParts(s *discordgo.Session, msg *discordgo.Message) []openrouter.ContentPart {
	return buildMessageParts("Mention message:\n"+renderMessageContext(s, msg), collectImageURLs(msg))
}

func buildMessageParts(text string, imageURLs []string) []openrouter.ContentPart {
	parts := []openrouter.ContentPart{openrouter.TextPart(text)}
	for _, url := range imageURLs {
		parts = append(parts, openrouter.ImageURLPart(url))
	}
	return parts
}

func renderMessageContext(s *discordgo.Session, msg *discordgo.Message) string {
	if msg == nil {
		return "(missing message)"
	}

	content := strings.TrimSpace(msg.Content)
	if content == "" {
		content = "(no text content)"
	}

	identity := resolveAuthorIdentity(s, msg)
	context := fmt.Sprintf(
		"Author display name: %s\nAuthor username: %s\nAuthor mention: %s\nAuthor ID: %s\nContent: %s",
		identity.displayName,
		identity.username,
		identity.mention,
		identity.userID,
		content,
	)

	imageCount := len(collectImageURLs(msg))
	if imageCount > 0 {
		return fmt.Sprintf("%s\nImages: %d attached below", context, imageCount)
	}

	return context
}

type authorIdentity struct {
	displayName string
	username    string
	mention     string
	userID      string
}

func resolveAuthorIdentity(s *discordgo.Session, msg *discordgo.Message) authorIdentity {
	identity := authorIdentity{
		displayName: "unknown",
		username:    "unknown",
		mention:     "(unknown mention)",
		userID:      "unknown",
	}

	if msg == nil || msg.Author == nil {
		return identity
	}

	identity.userID = msg.Author.ID
	if identity.userID != "" {
		identity.mention = renderUserMention(identity.userID)
	}

	if username := strings.TrimSpace(msg.Author.Username); username != "" {
		identity.username = username
		identity.displayName = username
	}
	if globalName := strings.TrimSpace(msg.Author.GlobalName); globalName != "" {
		identity.displayName = globalName
	}

	if member := messageAuthorMember(s, msg); member != nil {
		if displayName := strings.TrimSpace(memberDisplayName(member)); displayName != "" {
			identity.displayName = displayName
		}
		if member.User != nil && strings.TrimSpace(member.User.Username) != "" {
			identity.username = member.User.Username
		}
	}

	return identity
}

func messageAuthorMember(s *discordgo.Session, msg *discordgo.Message) *discordgo.Member {
	if msg == nil || msg.Author == nil {
		return nil
	}

	if msg.Member != nil {
		member := *msg.Member
		if member.User == nil {
			member.User = msg.Author
		}
		return &member
	}

	return resolveGuildMember(s, msg.GuildID, msg.Author.ID)
}

func memberDisplayName(member *discordgo.Member) string {
	if member == nil {
		return ""
	}
	if nick := strings.TrimSpace(member.Nick); nick != "" {
		return nick
	}
	if member.User == nil {
		return ""
	}
	if globalName := strings.TrimSpace(member.User.GlobalName); globalName != "" {
		return globalName
	}
	return strings.TrimSpace(member.User.Username)
}

func renderUserMention(userID string) string {
	if strings.TrimSpace(userID) == "" {
		return "(unknown mention)"
	}
	return "<@" + userID + ">"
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

func isPDFAttachment(attachment *discordgo.MessageAttachment) bool {
	if attachment == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(attachment.ContentType), "application/pdf") {
		return true
	}
	return strings.EqualFold(filepath.Ext(attachment.Filename), ".pdf")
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
	return b.replyPlain(s, msg, "I couldn't reach my model right now. Try again in a moment.")
}

func (b *Bot) replyPlain(s *discordgo.Session, msg *discordgo.Message, content string) error {
	b.logger.Debug("sending plain discord reply",
		"guild_id", msg.GuildID,
		"channel_id", msg.ChannelID,
		"message_id", msg.ID,
		"content_preview", previewForLog(content),
	)
	_, err := b.sendDiscordMessage(s, msg.ChannelID, &discordgo.MessageSend{
		Content: content,
		Reference: &discordgo.MessageReference{
			MessageID: msg.ID,
			ChannelID: msg.ChannelID,
			GuildID:   msg.GuildID,
		},
		AllowedMentions: &discordgo.MessageAllowedMentions{
			RepliedUser: false,
		},
	}, "send plain reply", "guild_id", msg.GuildID, "channel_id", msg.ChannelID, "message_id", msg.ID)
	return err
}

func (b *Bot) logIgnoredMessage(event *discordgo.MessageCreate, decision messageHandlingDecision) {
	if b.logger == nil {
		return
	}

	contentPreview := ""
	mentionLike := false
	attrs := []any{
		"reason", decision.reason,
		"direct_mention", decision.directMention,
		"bot_role_mention", decision.botRoleMention,
	}
	if event != nil && event.Message != nil {
		contentPreview = previewForLog(event.Message.Content)
		mentionLike = strings.Contains(strings.TrimSpace(event.Message.Content), "<@") || len(event.MentionRoles) > 0
		attrs = append(attrs,
			"guild_id", event.GuildID,
			"channel_id", event.ChannelID,
			"message_id", event.ID,
			"author_id", authorID(event.Message),
			"content_preview", contentPreview,
		)
	}

	if decision.reason == "discord state user unavailable" {
		b.logger.Warn("ignoring discord message", attrs...)
		return
	}

	if decision.directMention || decision.botRoleMention || mentionLike {
		b.logger.Info("ignoring discord message", attrs...)
		return
	}

	b.logger.Debug("ignoring discord message", attrs...)
}

func previewForLog(value string) string {
	value = strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if value == "" {
		return ""
	}
	if len(value) <= 180 {
		return value
	}
	return value[:177] + "..."
}

func (b *Bot) sendDiscordMessage(sender pollSender, channelID string, data *discordgo.MessageSend, operation string, attrs ...any) (*discordgo.Message, error) {
	if sender == nil {
		return nil, errors.New("discord sender was nil")
	}

	message := cloneMessageSend(data)
	var lastErr error
	for attempt := 1; attempt <= maxSendAttempts; attempt++ {
		sent, err := sender.ChannelMessageSendComplex(channelID, message)
		if err == nil {
			return sent, nil
		}
		lastErr = err

		if isUnknownMessageReferenceError(err) && message.Reference != nil {
			if b.logger != nil {
				b.logger.Warn(operation+" falling back to non-reply send", append(attrs, "attempt", attempt, "error", err)...)
			}
			message.Reference = nil
			continue
		}

		if attempt < maxSendAttempts && shouldRetryDiscordError(err) && sleepSendRetry(attempt) == nil {
			if b.logger != nil {
				b.logger.Warn(operation+" retrying after transient discord error", append(attrs, "attempt", attempt, "error", err)...)
			}
			continue
		}

		return nil, err
	}

	return nil, lastErr
}

func cloneMessageSend(data *discordgo.MessageSend) *discordgo.MessageSend {
	if data == nil {
		return &discordgo.MessageSend{}
	}

	cloned := *data
	if data.Reference != nil {
		reference := *data.Reference
		cloned.Reference = &reference
	}
	if data.AllowedMentions != nil {
		allowedMentions := *data.AllowedMentions
		cloned.AllowedMentions = &allowedMentions
	}
	return &cloned
}

func isUnknownMessageReferenceError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "MESSAGE_REFERENCE_UNKNOWN_MESSAGE")
}

func shouldRetryDiscordError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return shouldRetryDiscordTransportError(err) ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "timeout")
}

func shouldRetryDiscordTransportError(err error) bool {
	if err == nil {
		return false
	}

	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}

	return errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		strings.Contains(strings.ToLower(err.Error()), "connection reset by peer") ||
		strings.Contains(strings.ToLower(err.Error()), "broken pipe") ||
		strings.Contains(strings.ToLower(err.Error()), "bad handshake")
}

func sleepSendRetry(attempt int) error {
	delay := time.Duration(attempt*attempt) * 250 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	<-timer.C
	return nil
}
