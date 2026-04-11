package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/bwmarrin/discordgo"

	"greg/internal/openrouter"
)

type fakeToolClient struct {
	results []openrouter.ChatResult
	err     error
	calls   int
	tools   [][]openrouter.ToolDefinition
	models  []string
}

func (f *fakeToolClient) Complete(_ context.Context, _ []openrouter.Message) (string, error) {
	return "", nil
}

func (f *fakeToolClient) CompleteWithModel(_ context.Context, _ string, _ []openrouter.Message) (string, error) {
	return "", nil
}

func (f *fakeToolClient) Chat(_ context.Context, _ []openrouter.Message, tools []openrouter.ToolDefinition) (openrouter.ChatResult, error) {
	return f.ChatWithModel(context.Background(), "", nil, tools)
}

func (f *fakeToolClient) ChatWithModel(_ context.Context, model string, _ []openrouter.Message, tools []openrouter.ToolDefinition) (openrouter.ChatResult, error) {
	f.tools = append(f.tools, tools)
	f.models = append(f.models, model)
	if f.err != nil {
		return openrouter.ChatResult{}, f.err
	}
	if f.calls >= len(f.results) {
		return openrouter.ChatResult{}, nil
	}
	result := f.results[f.calls]
	f.calls++
	return result, nil
}

type fakeDiscordClient struct {
	channelIDs []string
	sent       []*discordgo.MessageSend
	history    []*discordgo.Message
	edits      []*discordgo.MessageEdit
	sendErrs   []error
	historyErr error
	editErr    error
	attempts   int
}

func (f *fakeDiscordClient) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.attempts++
	f.channelIDs = append(f.channelIDs, channelID)
	f.sent = append(f.sent, data)
	if len(f.sendErrs) > 0 {
		err := f.sendErrs[0]
		f.sendErrs = f.sendErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	return &discordgo.Message{ID: fmt.Sprintf("message-%d", f.attempts), ChannelID: channelID}, nil
}

func (f *fakeDiscordClient) ChannelMessages(_ string, _ int, _ string, _ string, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	return f.history, nil
}

func (f *fakeDiscordClient) ChannelMessageEditComplex(m *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.edits = append(f.edits, m)
	if f.editErr != nil {
		return nil, f.editErr
	}
	return &discordgo.Message{ID: m.ID, ChannelID: m.Channel}, nil
}

func TestNormalizePollToolArgs(t *testing.T) {
	t.Parallel()

	args, err := normalizePollToolArgs(pollToolArgs{
		Question:      "  Lunch? ",
		Answers:       []string{" Yes ", "No"},
		DurationHours: 12,
	})
	if err != nil {
		t.Fatalf("normalizePollToolArgs returned error: %v", err)
	}

	if args.Question != "Lunch?" {
		t.Fatalf("expected trimmed question, got %q", args.Question)
	}
	if args.DurationHours != 24 {
		t.Fatalf("expected duration to normalize to 24, got %d", args.DurationHours)
	}
	if len(args.Answers) != 2 || args.Answers[0] != "Yes" {
		t.Fatalf("unexpected answers: %#v", args.Answers)
	}
}

func TestNormalizeHistoryToolArgsDefaultsAndClamps(t *testing.T) {
	t.Parallel()

	args := normalizeHistoryToolArgs(historyToolArgs{
		MessageCount: 99,
	})

	if args.MessageCount != maxRecentHistoryCount {
		t.Fatalf("expected count to clamp to %d, got %d", maxRecentHistoryCount, args.MessageCount)
	}
	if args.Reason == "" {
		t.Fatal("expected default reason to be populated")
	}
}

func TestCompleteConversationWithToolsCreatesPollAndReturnsFinalText(t *testing.T) {
	t.Parallel()

	client := &fakeToolClient{
		results: []openrouter.ChatResult{
			{
				ToolCalls: []openrouter.ToolCall{
					{
						ID:   "call-1",
						Type: "function",
						Function: openrouter.ToolFunctionCall{
							Name:      createPollToolName,
							Arguments: `{"question":"Lunch?","answers":["Pizza","Sushi"],"allow_multiselect":true}`,
						},
					},
				},
			},
			{
				Content: "Created the poll.",
			},
		},
	}
	discord := &fakeDiscordClient{}

	b := &Bot{
		client:  client,
		discord: discord,
		logger:  slog.Default(),
		pending: make(map[string]*pendingHistoryConsent),
	}

	outcome, err := b.completeConversationWithTools(
		context.Background(),
		&conversationRequest{
			Model: "x-ai/grok-4.1",
			Message: &discordgo.Message{
				ID:        "msg-1",
				ChannelID: "channel-1",
				GuildID:   "guild-1",
			},
		},
		[]openrouter.Message{
			openrouter.TextMessage("system", "You are greg."),
			openrouter.TextMessage("user", "make a poll"),
		},
		false,
	)
	if err != nil {
		t.Fatalf("completeConversationWithTools returned error: %v", err)
	}

	if outcome.Pending != nil {
		t.Fatal("did not expect a pending history request")
	}
	if outcome.Content != "Created the poll." {
		t.Fatalf("expected final response %q, got %q", "Created the poll.", outcome.Content)
	}
	if len(discord.channelIDs) != 1 || discord.channelIDs[0] != "channel-1" {
		t.Fatalf("expected poll to be sent to channel-1, got %#v", discord.channelIDs)
	}
	if len(discord.sent) != 1 || discord.sent[0].Poll == nil {
		t.Fatal("expected poll payload to be sent")
	}
	if discord.sent[0].Poll.Question.Text != "Lunch?" {
		t.Fatalf("unexpected poll question %q", discord.sent[0].Poll.Question.Text)
	}
	if !discord.sent[0].Poll.AllowMultiselect {
		t.Fatal("expected poll to allow multiselect")
	}
	if discord.sent[0].Poll.Duration != defaultPollDuration {
		t.Fatalf("expected default duration %d, got %d", defaultPollDuration, discord.sent[0].Poll.Duration)
	}
	if discord.sent[0].Reference == nil || discord.sent[0].Reference.MessageID != "msg-1" {
		t.Fatalf("expected poll reply reference to triggering message, got %#v", discord.sent[0].Reference)
	}
	if len(client.tools) == 0 || len(client.tools[0]) != 1 || client.tools[0][0].Function.Name != createPollToolName {
		t.Fatalf("expected only poll tool to be exposed, got %#v", client.tools)
	}
	if len(client.models) == 0 || client.models[0] != "x-ai/grok-4.1" {
		t.Fatalf("expected model override to be forwarded, got %#v", client.models)
	}
}

func TestCompleteConversationWithToolsRequestsHistoryConsent(t *testing.T) {
	t.Parallel()

	client := &fakeToolClient{
		results: []openrouter.ChatResult{
			{
				ToolCalls: []openrouter.ToolCall{
					{
						ID:   "call-1",
						Type: "function",
						Function: openrouter.ToolFunctionCall{
							Name:      getRecentChannelHistoryToolName,
							Arguments: `{"reason":"Need the recent discussion","message_count":14}`,
						},
					},
				},
			},
		},
	}
	discord := &fakeDiscordClient{}

	b := &Bot{
		client:  client,
		discord: discord,
		logger:  slog.Default(),
		pending: make(map[string]*pendingHistoryConsent),
	}

	outcome, err := b.completeConversationWithTools(
		context.Background(),
		&conversationRequest{
			Model: "x-ai/grok-4.1",
			Message: &discordgo.Message{
				ID:        "msg-1",
				ChannelID: "channel-1",
				GuildID:   "guild-1",
				Author:    &discordgo.User{ID: "user-1"},
			},
		},
		[]openrouter.Message{
			openrouter.TextMessage("system", "You are greg."),
			openrouter.TextMessage("user", "what are we deciding?"),
		},
		true,
	)
	if err != nil {
		t.Fatalf("completeConversationWithTools returned error: %v", err)
	}

	if outcome.Pending == nil {
		t.Fatal("expected pending history consent request")
	}
	if outcome.Pending.RequestedCount != 14 {
		t.Fatalf("expected requested count 14, got %d", outcome.Pending.RequestedCount)
	}
	if len(discord.sent) != 1 {
		t.Fatalf("expected exactly one consent prompt, got %d", len(discord.sent))
	}
	if discord.sent[0].Content == "" || discord.sent[0].Components == nil {
		t.Fatalf("expected consent prompt content and buttons, got %#v", discord.sent[0])
	}
	if len(client.tools) == 0 || len(client.tools[0]) != 2 {
		t.Fatalf("expected poll and history tools to be exposed, got %#v", client.tools)
	}
	if _, ok := b.takePendingHistoryConsent("msg-1"); !ok {
		t.Fatal("expected pending history request to be stored")
	}
}

func TestFetchRecentChannelHistoryOrdersAndFiltersMessages(t *testing.T) {
	t.Parallel()

	discord := &fakeDiscordClient{
		history: []*discordgo.Message{
			{ID: "newest", Type: discordgo.MessageTypeDefault, Content: "newest"},
			{ID: "skip-empty", Type: discordgo.MessageTypeDefault, Content: "   "},
			{ID: "skip-system", Type: discordgo.MessageTypeGuildMemberJoin, Content: "joined"},
			{ID: "oldest", Type: discordgo.MessageTypeReply, Content: "oldest"},
		},
	}

	b := &Bot{
		discord: discord,
		logger:  slog.Default(),
	}

	history, err := b.fetchRecentChannelHistory(&discordgo.Message{
		ID:        "trigger",
		ChannelID: "channel-1",
	}, 12)
	if err != nil {
		t.Fatalf("fetchRecentChannelHistory returned error: %v", err)
	}

	if len(history) != 2 {
		t.Fatalf("expected 2 useful messages, got %d", len(history))
	}
	if history[0].ID != "oldest" || history[1].ID != "newest" {
		t.Fatalf("expected oldest-first ordering, got %#v", []string{history[0].ID, history[1].ID})
	}
}

func TestSendDiscordMessageFallsBackWithoutReference(t *testing.T) {
	t.Parallel()

	discord := &fakeDiscordClient{
		sendErrs: []error{
			errors.New(`HTTP 400 Bad Request, {"message":"Invalid Form Body","errors":{"message_reference":{"_errors":[{"code":"MESSAGE_REFERENCE_UNKNOWN_MESSAGE","message":"Unknown message"}]}}}`),
			nil,
		},
	}
	b := &Bot{logger: slog.Default()}

	sent, err := b.sendDiscordMessage(discord, "channel-1", &discordgo.MessageSend{
		Content: "hello",
		Reference: &discordgo.MessageReference{
			MessageID: "missing-message",
			ChannelID: "channel-1",
			GuildID:   "guild-1",
		},
	}, "send response")
	if err != nil {
		t.Fatalf("sendDiscordMessage returned error: %v", err)
	}
	if sent == nil || sent.ID != "message-2" {
		t.Fatalf("expected successful send after fallback, got %#v", sent)
	}
	if discord.attempts != 2 {
		t.Fatalf("expected 2 send attempts, got %d", discord.attempts)
	}
	if len(discord.sent) == 0 || discord.sent[len(discord.sent)-1].Reference != nil {
		t.Fatalf("expected retry without message reference, got %#v", discord.sent)
	}
}
