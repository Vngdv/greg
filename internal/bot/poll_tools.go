package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"greg/internal/openrouter"
)

const (
	createPollToolName              = "create_discord_poll"
	getRecentChannelHistoryToolName = "get_recent_channel_history"
	defaultPollDuration             = 24
	defaultRecentHistoryCount       = 12
	maxRecentHistoryCount           = 20
	maxToolIterations               = 4
	historyConsentTimeout           = 30 * time.Second
	customIDHistoryConsent          = "history-consent"
	historyConsentAllowAction       = "allow"
	historyConsentSkipAction        = "skip"
)

const pollToolSystemPrompt = "You may call create_discord_poll when the user explicitly asks you to create a poll, vote, or quick multiple-choice decision in the current Discord channel. Use it only for real poll requests, not ordinary questions."

const historyToolSystemPrompt = "You may call get_recent_channel_history only when the current mention, reply chain, retrieved memory, and attached images are not enough to answer reliably. Use it sparingly, only when the missing context is likely to be in the recent same-channel discussion. Do not call it for routine questions or as a default step. The user must grant permission before any recent messages are read."

var allowedPollDurations = []int{1, 4, 8, 24, 72, 168}

type pollToolArgs struct {
	Question         string   `json:"question"`
	Answers          []string `json:"answers"`
	AllowMultiselect bool     `json:"allow_multiselect"`
	DurationHours    int      `json:"duration_hours"`
}

type historyToolArgs struct {
	Reason       string `json:"reason"`
	MessageCount int    `json:"message_count"`
}

type pollToolResult struct {
	OK               bool   `json:"ok"`
	Message          string `json:"message"`
	Error            string `json:"error,omitempty"`
	MessageID        string `json:"message_id,omitempty"`
	ChannelID        string `json:"channel_id,omitempty"`
	Question         string `json:"question,omitempty"`
	AnswerCount      int    `json:"answer_count,omitempty"`
	AllowMultiselect bool   `json:"allow_multiselect,omitempty"`
	DurationHours    int    `json:"duration_hours,omitempty"`
}

type historyToolResult struct {
	OK             bool   `json:"ok"`
	Message        string `json:"message"`
	Error          string `json:"error,omitempty"`
	RequestedCount int    `json:"requested_count,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type conversationRequest struct {
	Message                 *discordgo.Message
	Model                   string
	SystemPrompt            string
	RetrievedPrompt         string
	ResponsePrefix          string
	QueryText               string
	StoreConversationMemory bool
}

type conversationRunOptions struct {
	RecentHistory     []*discordgo.Message
	ExtraSystemNote   string
	VisiblePrefix     string
	EnableHistoryTool bool
}

type conversationOutcome struct {
	Content string
	Pending *pendingHistoryConsent
}

type toolExecutionOutcome struct {
	Result  any
	Pending *pendingHistoryConsent
}

type pendingHistoryConsent struct {
	ID                      string
	OriginalMessage         *discordgo.Message
	PromptMessageID         string
	Model                   string
	SystemPrompt            string
	RetrievedPrompt         string
	ResponsePrefix          string
	QueryText               string
	StoreConversationMemory bool
	RequestedCount          int
	Reason                  string
	CreatedAt               time.Time
	ExpiresAt               time.Time
}

func (p *pendingHistoryConsent) toConversationRequest() *conversationRequest {
	if p == nil {
		return nil
	}

	return &conversationRequest{
		Message:                 p.OriginalMessage,
		Model:                   p.Model,
		SystemPrompt:            p.SystemPrompt,
		RetrievedPrompt:         p.RetrievedPrompt,
		ResponsePrefix:          p.ResponsePrefix,
		QueryText:               p.QueryText,
		StoreConversationMemory: p.StoreConversationMemory,
	}
}

func (b *Bot) runConversationRequest(ctx context.Context, req *conversationRequest, opts conversationRunOptions) error {
	if req == nil {
		return errors.New("conversation request was nil")
	}
	if req.Message == nil {
		return errors.New("conversation request message was nil")
	}

	contextMessages, err := b.buildContextMessagesWithRecentHistory(b.session, req.Message, req.SystemPrompt, req.RetrievedPrompt, opts.RecentHistory, opts.ExtraSystemNote)
	if err != nil {
		return fmt.Errorf("build context: %w", err)
	}

	b.logger.Debug("built model context",
		"guild_id", req.Message.GuildID,
		"channel_id", req.Message.ChannelID,
		"message_id", req.Message.ID,
		"message_count", len(contextMessages),
		"recent_history_count", len(opts.RecentHistory),
		"history_tool_enabled", opts.EnableHistoryTool,
	)

	outcome, err := b.completeConversationWithTools(ctx, req, contextMessages, opts.EnableHistoryTool)
	if err != nil {
		return err
	}
	if outcome.Pending != nil {
		return nil
	}

	response := strings.TrimSpace(outcome.Content)
	if strings.TrimSpace(opts.VisiblePrefix) != "" {
		response = joinResponseParts(opts.VisiblePrefix, response)
	}
	if strings.TrimSpace(req.ResponsePrefix) != "" {
		response = joinResponseParts(req.ResponsePrefix, response)
	}

	b.logger.Info("model completed discord message",
		"guild_id", req.Message.GuildID,
		"channel_id", req.Message.ChannelID,
		"message_id", req.Message.ID,
		"model", req.Model,
		"response_preview", previewForLog(response),
	)

	if err := b.sendResponseChunks(req.Message, response); err != nil {
		return err
	}

	if req.StoreConversationMemory && req.QueryText != "" {
		go b.maybeStoreConversationMemory(req.Message, req.QueryText, response)
	}

	return nil
}

func joinResponseParts(parts ...string) string {
	var kept []string
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			kept = append(kept, part)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n\n"))
}

func (b *Bot) sendResponseChunks(msg *discordgo.Message, response string) error {
	if msg == nil {
		return errors.New("response message was nil")
	}

	chunks := splitDiscordMessage(response)
	for _, chunk := range chunks {
		if _, err := b.sendDiscordMessage(b.discord, msg.ChannelID, &discordgo.MessageSend{
			Content: chunk,
			Reference: &discordgo.MessageReference{
				MessageID: msg.ID,
				ChannelID: msg.ChannelID,
				GuildID:   msg.GuildID,
			},
			AllowedMentions: &discordgo.MessageAllowedMentions{
				RepliedUser: false,
			},
		}, "send response", "guild_id", msg.GuildID, "channel_id", msg.ChannelID, "message_id", msg.ID); err != nil {
			return err
		}
	}

	b.logger.Info("sent discord response",
		"guild_id", msg.GuildID,
		"channel_id", msg.ChannelID,
		"message_id", msg.ID,
		"chunk_count", len(chunks),
	)

	return nil
}

func (b *Bot) completeConversationWithTools(ctx context.Context, req *conversationRequest, messages []openrouter.Message, enableHistoryTool bool) (conversationOutcome, error) {
	if b.client == nil {
		return conversationOutcome{}, errors.New("model client was nil")
	}
	if req == nil || req.Message == nil {
		return conversationOutcome{}, errors.New("conversation request or message was nil")
	}

	conversation := append(toolSystemMessages(enableHistoryTool), messages...)
	var lastToolMessage string
	tools := modelToolDefinitions(enableHistoryTool)

	for iteration := 0; iteration < maxToolIterations; iteration++ {
		b.logger.Debug("running tool-capable completion",
			"message_id", req.Message.ID,
			"channel_id", req.Message.ChannelID,
			"guild_id", req.Message.GuildID,
			"model", req.Model,
			"iteration", iteration+1,
			"conversation_messages", len(conversation),
			"tool_count", len(tools),
		)
		result, err := b.client.ChatWithModel(ctx, req.Model, conversation, tools)
		if err != nil {
			return conversationOutcome{}, err
		}

		if len(result.ToolCalls) == 0 {
			if strings.TrimSpace(result.Content) != "" {
				return conversationOutcome{Content: result.Content}, nil
			}
			if strings.TrimSpace(lastToolMessage) != "" {
				return conversationOutcome{Content: lastToolMessage}, nil
			}
			return conversationOutcome{}, errors.New("model response was empty after tool execution")
		}

		if enableHistoryTool {
			if historyCall, ok := firstToolCallByName(result.ToolCalls, getRecentChannelHistoryToolName); ok {
				execution := b.executeToolCall(ctx, req, historyCall)
				if execution.Pending != nil {
					return conversationOutcome{Pending: execution.Pending}, nil
				}
				okResult, message, errorText := summarizeToolExecution(execution.Result)
				b.logger.Info("tool call completed",
					"message_id", req.Message.ID,
					"channel_id", req.Message.ChannelID,
					"guild_id", req.Message.GuildID,
					"tool_name", historyCall.Function.Name,
					"tool_call_id", historyCall.ID,
					"ok", okResult,
					"result_message", message,
					"error", errorText,
				)
				if okResult {
					lastToolMessage = message
				}
				conversation = append(conversation, openrouter.AssistantToolCallsMessage(result.Content, result.ToolCalls))
				conversation = append(conversation, openrouter.ToolResultMessage(historyCall.ID, mustJSON(execution.Result)))
				continue
			}
		}

		conversation = append(conversation, openrouter.AssistantToolCallsMessage(result.Content, result.ToolCalls))

		for _, toolCall := range result.ToolCalls {
			b.logger.Info("executing model tool call",
				"message_id", req.Message.ID,
				"channel_id", req.Message.ChannelID,
				"guild_id", req.Message.GuildID,
				"tool_name", toolCall.Function.Name,
				"tool_call_id", toolCall.ID,
			)
			execution := b.executeToolCall(ctx, req, toolCall)
			if execution.Pending != nil {
				return conversationOutcome{Pending: execution.Pending}, nil
			}
			okResult, message, errorText := summarizeToolExecution(execution.Result)
			if okResult {
				lastToolMessage = message
			}
			b.logger.Info("tool call completed",
				"message_id", req.Message.ID,
				"channel_id", req.Message.ChannelID,
				"guild_id", req.Message.GuildID,
				"tool_name", toolCall.Function.Name,
				"tool_call_id", toolCall.ID,
				"ok", okResult,
				"result_message", message,
				"error", errorText,
			)
			conversation = append(conversation, openrouter.ToolResultMessage(toolCall.ID, mustJSON(execution.Result)))
		}
	}

	if strings.TrimSpace(lastToolMessage) != "" {
		return conversationOutcome{Content: lastToolMessage}, nil
	}
	return conversationOutcome{}, errors.New("tool execution exceeded maximum iterations")
}

func toolSystemMessages(enableHistoryTool bool) []openrouter.Message {
	messages := []openrouter.Message{
		openrouter.TextMessage("system", pollToolSystemPrompt),
	}
	if enableHistoryTool {
		messages = append(messages, openrouter.TextMessage("system", historyToolSystemPrompt))
	}
	return messages
}

func modelToolDefinitions(enableHistoryTool bool) []openrouter.ToolDefinition {
	tools := []openrouter.ToolDefinition{
		{
			Type: "function",
			Function: openrouter.ToolFunction{
				Name:        createPollToolName,
				Description: "Create a native Discord poll reply in the current channel.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"question": map[string]any{
							"type":        "string",
							"description": "The poll question shown to Discord users.",
						},
						"answers": map[string]any{
							"type":        "array",
							"description": "A list of 2 to 10 poll answer choices.",
							"items": map[string]any{
								"type": "string",
							},
							"minItems": 2,
							"maxItems": 10,
						},
						"allow_multiselect": map[string]any{
							"type":        "boolean",
							"description": "Whether users can choose multiple answers.",
						},
						"duration_hours": map[string]any{
							"type":        "integer",
							"description": "Poll duration in hours. Defaults to 24. Prefer one of 1, 4, 8, 24, 72, or 168.",
						},
					},
					"required": []string{"question", "answers"},
				},
			},
		},
	}

	if enableHistoryTool {
		tools = append(tools, openrouter.ToolDefinition{
			Type: "function",
			Function: openrouter.ToolFunction{
				Name:        getRecentChannelHistoryToolName,
				Description: "Ask the user for permission, then retrieve recent same-channel messages posted before the current message for extra context.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"reason": map[string]any{
							"type":        "string",
							"description": "Short user-facing reason why recent channel history is needed to answer reliably.",
						},
						"message_count": map[string]any{
							"type":        "integer",
							"description": "How many prior messages to read, between 1 and 20. Defaults to 12.",
						},
					},
				},
			},
		})
	}

	return tools
}

func firstToolCallByName(toolCalls []openrouter.ToolCall, name string) (openrouter.ToolCall, bool) {
	for _, toolCall := range toolCalls {
		if toolCall.Function.Name == name {
			return toolCall, true
		}
	}
	return openrouter.ToolCall{}, false
}

func (b *Bot) executeToolCall(_ context.Context, req *conversationRequest, toolCall openrouter.ToolCall) toolExecutionOutcome {
	switch toolCall.Function.Name {
	case createPollToolName:
		return toolExecutionOutcome{Result: b.executeCreatePollTool(req.Message, toolCall.Function.Arguments)}
	case getRecentChannelHistoryToolName:
		return b.executeRecentHistoryTool(req, toolCall.Function.Arguments)
	default:
		return toolExecutionOutcome{
			Result: historyToolResult{
				OK:      false,
				Message: "",
				Error:   "unknown tool name",
			},
		}
	}
}

func summarizeToolExecution(result any) (bool, string, string) {
	switch value := result.(type) {
	case pollToolResult:
		return value.OK, value.Message, value.Error
	case historyToolResult:
		return value.OK, value.Message, value.Error
	default:
		return false, "", ""
	}
}

func (b *Bot) executeCreatePollTool(msg *discordgo.Message, rawArgs string) pollToolResult {
	if msg == nil {
		return pollToolResult{OK: false, Error: "triggering message was missing"}
	}
	if b.discord == nil {
		return pollToolResult{OK: false, Error: "discord client was unavailable"}
	}

	var args pollToolArgs
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return pollToolResult{OK: false, Error: "invalid poll tool arguments"}
	}

	normalized, err := normalizePollToolArgs(args)
	if err != nil {
		return pollToolResult{OK: false, Error: err.Error()}
	}

	message, err := b.sendDiscordMessage(b.discord, msg.ChannelID, &discordgo.MessageSend{
		Poll: buildDiscordPoll(normalized),
		Reference: &discordgo.MessageReference{
			MessageID: msg.ID,
			ChannelID: msg.ChannelID,
			GuildID:   msg.GuildID,
		},
		AllowedMentions: &discordgo.MessageAllowedMentions{
			RepliedUser: false,
		},
	}, "create discord poll", "guild_id", msg.GuildID, "channel_id", msg.ChannelID, "message_id", msg.ID)
	if err != nil {
		b.logger.Error("create discord poll", "channel_id", msg.ChannelID, "message_id", msg.ID, "error", err)
		return pollToolResult{OK: false, Error: fmt.Sprintf("discord poll creation failed: %v", err)}
	}

	return pollToolResult{
		OK:               true,
		Message:          fmt.Sprintf("Created a poll reply with %d options.", len(normalized.Answers)),
		MessageID:        message.ID,
		ChannelID:        msg.ChannelID,
		Question:         normalized.Question,
		AnswerCount:      len(normalized.Answers),
		AllowMultiselect: normalized.AllowMultiselect,
		DurationHours:    normalized.DurationHours,
	}
}

func (b *Bot) executeRecentHistoryTool(req *conversationRequest, rawArgs string) toolExecutionOutcome {
	if req == nil || req.Message == nil {
		return toolExecutionOutcome{Result: historyToolResult{OK: false, Error: "triggering message was missing"}}
	}
	if b.discord == nil {
		return toolExecutionOutcome{Result: historyToolResult{OK: false, Error: "discord client was unavailable"}}
	}

	var args historyToolArgs
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return toolExecutionOutcome{Result: historyToolResult{OK: false, Error: "invalid history tool arguments"}}
	}

	normalized := normalizeHistoryToolArgs(args)
	promptMessage, err := b.sendDiscordMessage(b.discord, req.Message.ChannelID, &discordgo.MessageSend{
		Content:    historyConsentPromptContent(normalized),
		Components: historyConsentComponents(req.Message.ID),
		Reference: &discordgo.MessageReference{
			MessageID: req.Message.ID,
			ChannelID: req.Message.ChannelID,
			GuildID:   req.Message.GuildID,
		},
		AllowedMentions: &discordgo.MessageAllowedMentions{
			RepliedUser: false,
		},
	}, "request history consent", "guild_id", req.Message.GuildID, "channel_id", req.Message.ChannelID, "message_id", req.Message.ID)
	if err != nil {
		return toolExecutionOutcome{
			Result: historyToolResult{
				OK:             false,
				Error:          fmt.Sprintf("failed to request permission for channel history: %v", err),
				RequestedCount: normalized.MessageCount,
				Reason:         normalized.Reason,
			},
		}
	}

	pending := &pendingHistoryConsent{
		ID:                      req.Message.ID,
		OriginalMessage:         req.Message,
		PromptMessageID:         promptMessage.ID,
		Model:                   req.Model,
		SystemPrompt:            req.SystemPrompt,
		RetrievedPrompt:         req.RetrievedPrompt,
		ResponsePrefix:          req.ResponsePrefix,
		QueryText:               req.QueryText,
		StoreConversationMemory: req.StoreConversationMemory,
		RequestedCount:          normalized.MessageCount,
		Reason:                  normalized.Reason,
		CreatedAt:               time.Now().UTC(),
		ExpiresAt:               time.Now().UTC().Add(historyConsentTimeout),
	}

	b.storePendingHistoryConsent(pending)
	go b.expirePendingHistoryConsent(pending.ID)

	return toolExecutionOutcome{Pending: pending}
}

func (b *Bot) storePendingHistoryConsent(pending *pendingHistoryConsent) {
	if pending == nil {
		return
	}

	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	b.pending[pending.ID] = pending
}

func (b *Bot) takePendingHistoryConsent(id string) (*pendingHistoryConsent, bool) {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()

	pending, ok := b.pending[id]
	if !ok {
		return nil, false
	}
	delete(b.pending, id)
	return pending, true
}

func (b *Bot) takePendingHistoryConsentForUser(id, userID string) (*pendingHistoryConsent, string) {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()

	pending, ok := b.pending[id]
	if !ok {
		return nil, "missing"
	}
	if userID == "" || pending.OriginalMessage == nil || authorID(pending.OriginalMessage) != userID {
		return pending, "forbidden"
	}

	delete(b.pending, id)
	return pending, "ok"
}

func (b *Bot) expirePendingHistoryConsent(id string) {
	timer := time.NewTimer(historyConsentTimeout)
	defer timer.Stop()
	<-timer.C

	pending, ok := b.takePendingHistoryConsent(id)
	if !ok {
		return
	}

	if err := b.updateHistoryConsentPromptMessage(pending, historyConsentResolvedContent("expired", pending)); err != nil {
		b.logger.Warn("update expired history consent prompt", "message_id", pending.ID, "error", err)
	}

	go b.resumePendingHistoryRequest(pending, "expired")
}

func (b *Bot) resumePendingHistoryRequest(pending *pendingHistoryConsent, decision string) {
	if pending == nil {
		return
	}

	req := pending.toConversationRequest()
	if req == nil || req.Message == nil {
		return
	}

	if b.session != nil {
		_ = b.session.ChannelTyping(req.Message.ChannelID)
	}

	opts := conversationRunOptions{
		EnableHistoryTool: false,
	}

	switch decision {
	case "approved":
		recentHistory, err := b.fetchRecentChannelHistory(req.Message, pending.RequestedCount)
		if err != nil {
			b.logger.Error("fetch recent channel history", "message_id", req.Message.ID, "error", err)
			opts.VisiblePrefix = "I couldn't load recent channel history, so I answered without it."
			opts.ExtraSystemNote = "Recent channel history could not be loaded. Continue using only the existing context."
			break
		}
		opts.RecentHistory = recentHistory
	case "denied":
		opts.VisiblePrefix = "I answered without reading recent channel history because you chose not to share it."
		opts.ExtraSystemNote = "The user declined permission to read recent channel history. Continue using only the available context and do not ask again for this request."
	case "expired":
		opts.VisiblePrefix = "I answered without reading recent channel history because I did not get permission to read it."
		opts.ExtraSystemNote = "The user did not grant permission to read recent channel history. Continue using only the available context and do not ask again for this request."
	default:
		opts.ExtraSystemNote = "Recent channel history is unavailable for this request. Continue using only the available context."
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := b.runConversationRequest(ctx, req, opts); err != nil {
		b.logger.Error("resume pending history request", "message_id", req.Message.ID, "decision", decision, "error", err)
		if sendErr := b.replyWithError(b.session, req.Message); sendErr != nil {
			b.logger.Error("reply with error after pending history failure", "message_id", req.Message.ID, "error", sendErr)
		}
	}
}

func (b *Bot) fetchRecentChannelHistory(msg *discordgo.Message, count int) ([]*discordgo.Message, error) {
	if msg == nil {
		return nil, errors.New("message was nil")
	}
	if b.discord == nil {
		return nil, errors.New("discord client was unavailable")
	}

	messages, err := b.discord.ChannelMessages(msg.ChannelID, clampHistoryMessageCount(count), msg.ID, "", "")
	if err != nil {
		return nil, err
	}

	filtered := make([]*discordgo.Message, 0, len(messages))
	for _, item := range messages {
		if !isUsefulRecentHistoryMessage(item) {
			continue
		}
		filtered = append(filtered, item)
	}

	for left, right := 0, len(filtered)-1; left < right; left, right = left+1, right-1 {
		filtered[left], filtered[right] = filtered[right], filtered[left]
	}

	return filtered, nil
}

func isUsefulRecentHistoryMessage(msg *discordgo.Message) bool {
	if msg == nil || msg.ID == "" {
		return false
	}

	switch msg.Type {
	case discordgo.MessageTypeDefault, discordgo.MessageTypeReply, discordgo.MessageTypeChatInputCommand, discordgo.MessageTypeContextMenuCommand:
	default:
		return false
	}

	return strings.TrimSpace(msg.Content) != "" || len(collectImageURLs(msg)) > 0
}

func historyConsentPromptContent(args historyToolArgs) string {
	return strings.TrimSpace(fmt.Sprintf(
		"I need your permission before I read recent channel history for this request.\nReason: %s\nIf you allow it, I'll read up to %d messages posted before your message in this channel.",
		args.Reason,
		args.MessageCount,
	))
}

func historyConsentResolvedContent(status string, pending *pendingHistoryConsent) string {
	if pending == nil {
		return "This history request is no longer active."
	}

	switch status {
	case "approved":
		return fmt.Sprintf("Recent channel history approved. I can read up to %d earlier messages in this channel for this request.", pending.RequestedCount)
	case "denied":
		return "Recent channel history declined. I will answer without reading earlier channel messages."
	default:
		return "Recent channel history request expired. I will answer without reading earlier channel messages."
	}
}

func historyConsentComponents(requestID string) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.Button{
					Label:    "Allow history",
					Style:    discordgo.SuccessButton,
					CustomID: buildHistoryConsentCustomID(historyConsentAllowAction, requestID),
				},
				discordgo.Button{
					Label:    "Continue without history",
					Style:    discordgo.SecondaryButton,
					CustomID: buildHistoryConsentCustomID(historyConsentSkipAction, requestID),
				},
			},
		},
	}
}

func buildHistoryConsentCustomID(action, requestID string) string {
	return strings.Join([]string{customIDHistoryConsent, action, requestID}, "|")
}

func normalizePollToolArgs(args pollToolArgs) (pollToolArgs, error) {
	args.Question = strings.TrimSpace(args.Question)
	if args.Question == "" {
		return pollToolArgs{}, errors.New("poll question is required")
	}

	answers := make([]string, 0, len(args.Answers))
	for _, answer := range args.Answers {
		answer = strings.TrimSpace(answer)
		if answer == "" {
			return pollToolArgs{}, errors.New("poll answers cannot be empty")
		}
		answers = append(answers, answer)
	}

	if len(answers) < 2 {
		return pollToolArgs{}, errors.New("poll requires at least 2 answers")
	}
	if len(answers) > 10 {
		return pollToolArgs{}, errors.New("poll supports at most 10 answers")
	}

	args.Answers = answers
	args.DurationHours = normalizePollDuration(args.DurationHours)
	return args, nil
}

func normalizeHistoryToolArgs(args historyToolArgs) historyToolArgs {
	args.Reason = strings.TrimSpace(args.Reason)
	if args.Reason == "" {
		args.Reason = "I need a little more recent channel context to answer accurately."
	}
	args.MessageCount = clampHistoryMessageCount(args.MessageCount)
	return args
}

func clampHistoryMessageCount(count int) int {
	if count <= 0 {
		return defaultRecentHistoryCount
	}
	if count > maxRecentHistoryCount {
		return maxRecentHistoryCount
	}
	return count
}

func normalizePollDuration(hours int) int {
	if hours <= 0 {
		return defaultPollDuration
	}

	for _, allowed := range allowedPollDurations {
		if hours <= allowed {
			return allowed
		}
	}

	return allowedPollDurations[len(allowedPollDurations)-1]
}

func buildDiscordPoll(args pollToolArgs) *discordgo.Poll {
	answers := make([]discordgo.PollAnswer, 0, len(args.Answers))
	for _, answer := range args.Answers {
		answers = append(answers, discordgo.PollAnswer{
			Media: &discordgo.PollMedia{
				Text: answer,
			},
		})
	}

	return &discordgo.Poll{
		Question: discordgo.PollMedia{
			Text: args.Question,
		},
		Answers:          answers,
		AllowMultiselect: args.AllowMultiselect,
		LayoutType:       discordgo.PollLayoutTypeDefault,
		Duration:         args.DurationHours,
	}
}

func (b *Bot) updateHistoryConsentPromptMessage(pending *pendingHistoryConsent, content string) error {
	if pending == nil {
		return errors.New("pending history consent was nil")
	}
	if b.discord == nil {
		return errors.New("discord client was unavailable")
	}

	_, err := b.discord.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID:         pending.PromptMessageID,
		Channel:    pending.OriginalMessage.ChannelID,
		Content:    &content,
		Components: &[]discordgo.MessageComponent{},
	})
	return err
}

func mustJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return `{"ok":false,"error":"tool result encoding failed"}`
	}
	return string(data)
}
