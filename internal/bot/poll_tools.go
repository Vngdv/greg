package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"greg/internal/openrouter"
)

const (
	createPollToolName   = "create_discord_poll"
	defaultPollDuration  = 24
	maxToolIterations    = 4
	pollToolSystemPrompt = "You may call create_discord_poll when the user explicitly asks you to create a poll, vote, or quick multiple-choice decision in the current Discord channel. Use it only for real poll requests, not ordinary questions."
)

var allowedPollDurations = []int{1, 4, 8, 24, 72, 168}

type pollToolArgs struct {
	Question         string   `json:"question"`
	Answers          []string `json:"answers"`
	AllowMultiselect bool     `json:"allow_multiselect"`
	DurationHours    int      `json:"duration_hours"`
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

func (b *Bot) completeConversationWithTools(ctx context.Context, model string, msg *discordgo.Message, messages []openrouter.Message) (string, error) {
	if b.client == nil {
		return "", errors.New("model client was nil")
	}

	conversation := append([]openrouter.Message{
		openrouter.TextMessage("system", pollToolSystemPrompt),
	}, messages...)

	var lastToolMessage string
	tools := pollToolDefinitions()

	for iteration := 0; iteration < maxToolIterations; iteration++ {
		b.logger.Debug("running tool-capable completion",
			"message_id", msg.ID,
			"channel_id", msg.ChannelID,
			"guild_id", msg.GuildID,
			"model", model,
			"iteration", iteration+1,
			"conversation_messages", len(conversation),
		)
		result, err := b.client.ChatWithModel(ctx, model, conversation, tools)
		if err != nil {
			return "", err
		}

		if len(result.ToolCalls) == 0 {
			if strings.TrimSpace(result.Content) != "" {
				return result.Content, nil
			}
			if strings.TrimSpace(lastToolMessage) != "" {
				return lastToolMessage, nil
			}
			return "", errors.New("model response was empty after tool execution")
		}

		conversation = append(conversation, openrouter.AssistantToolCallsMessage(result.Content, result.ToolCalls))

		for _, toolCall := range result.ToolCalls {
			b.logger.Info("executing model tool call",
				"message_id", msg.ID,
				"channel_id", msg.ChannelID,
				"guild_id", msg.GuildID,
				"tool_name", toolCall.Function.Name,
				"tool_call_id", toolCall.ID,
			)
			toolResult := b.executeToolCall(ctx, msg, toolCall)
			if toolResult.OK {
				lastToolMessage = toolResult.Message
			}
			b.logger.Info("tool call completed",
				"message_id", msg.ID,
				"channel_id", msg.ChannelID,
				"guild_id", msg.GuildID,
				"tool_name", toolCall.Function.Name,
				"tool_call_id", toolCall.ID,
				"ok", toolResult.OK,
				"result_message", toolResult.Message,
				"error", toolResult.Error,
			)
			conversation = append(conversation, openrouter.ToolResultMessage(toolCall.ID, mustJSON(toolResult)))
		}
	}

	if strings.TrimSpace(lastToolMessage) != "" {
		return lastToolMessage, nil
	}
	return "", errors.New("tool execution exceeded maximum iterations")
}

func pollToolDefinitions() []openrouter.ToolDefinition {
	return []openrouter.ToolDefinition{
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
}

func (b *Bot) executeToolCall(ctx context.Context, msg *discordgo.Message, toolCall openrouter.ToolCall) pollToolResult {
	switch toolCall.Function.Name {
	case createPollToolName:
		return b.executeCreatePollTool(ctx, msg, toolCall.Function.Arguments)
	default:
		return pollToolResult{
			OK:    false,
			Error: "unknown tool name",
		}
	}
}

func (b *Bot) executeCreatePollTool(_ context.Context, msg *discordgo.Message, rawArgs string) pollToolResult {
	if msg == nil {
		return pollToolResult{OK: false, Error: "triggering message was missing"}
	}
	if b.pollSender == nil {
		return pollToolResult{OK: false, Error: "poll sender was unavailable"}
	}

	var args pollToolArgs
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return pollToolResult{OK: false, Error: "invalid poll tool arguments"}
	}

	normalized, err := normalizePollToolArgs(args)
	if err != nil {
		return pollToolResult{OK: false, Error: err.Error()}
	}

	message, err := b.sendDiscordMessage(b.pollSender, msg.ChannelID, &discordgo.MessageSend{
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

func mustJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return `{"ok":false,"error":"tool result encoding failed"}`
	}
	return string(data)
}
