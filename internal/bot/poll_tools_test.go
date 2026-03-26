package bot

import (
	"context"
	"errors"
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

type fakePollSender struct {
	channelID string
	data      *discordgo.MessageSend
	errs      []error
	attempts  int
}

func (f *fakePollSender) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.attempts++
	f.channelID = channelID
	f.data = data
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	return &discordgo.Message{ID: "poll-message"}, nil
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
	sender := &fakePollSender{}

	b := &Bot{
		client:     client,
		pollSender: sender,
		logger:     slog.Default(),
	}

	response, err := b.completeConversationWithTools(
		context.Background(),
		"x-ai/grok-4.1",
		&discordgo.Message{
			ID:        "msg-1",
			ChannelID: "channel-1",
			GuildID:   "guild-1",
		},
		[]openrouter.Message{
			openrouter.TextMessage("system", "You are greg."),
			openrouter.TextMessage("user", "make a poll"),
		},
	)
	if err != nil {
		t.Fatalf("completeConversationWithTools returned error: %v", err)
	}

	if response != "Created the poll." {
		t.Fatalf("expected final response %q, got %q", "Created the poll.", response)
	}
	if sender.channelID != "channel-1" {
		t.Fatalf("expected poll to be sent to channel-1, got %q", sender.channelID)
	}
	if sender.data == nil || sender.data.Poll == nil {
		t.Fatal("expected poll payload to be sent")
	}
	if sender.data.Poll.Question.Text != "Lunch?" {
		t.Fatalf("unexpected poll question %q", sender.data.Poll.Question.Text)
	}
	if !sender.data.Poll.AllowMultiselect {
		t.Fatal("expected poll to allow multiselect")
	}
	if sender.data.Poll.Duration != defaultPollDuration {
		t.Fatalf("expected default duration %d, got %d", defaultPollDuration, sender.data.Poll.Duration)
	}
	if sender.data.Reference == nil || sender.data.Reference.MessageID != "msg-1" {
		t.Fatalf("expected poll reply reference to triggering message, got %#v", sender.data.Reference)
	}
	if len(client.tools) == 0 || len(client.tools[0]) != 1 || client.tools[0][0].Function.Name != createPollToolName {
		t.Fatalf("expected poll tool to be exposed to the model, got %#v", client.tools)
	}
	if len(client.models) == 0 || client.models[0] != "x-ai/grok-4.1" {
		t.Fatalf("expected model override to be forwarded, got %#v", client.models)
	}
}

func TestSendDiscordMessageFallsBackWithoutReference(t *testing.T) {
	t.Parallel()

	sender := &fakePollSender{
		errs: []error{
			errors.New(`HTTP 400 Bad Request, {"message":"Invalid Form Body","errors":{"message_reference":{"_errors":[{"code":"MESSAGE_REFERENCE_UNKNOWN_MESSAGE","message":"Unknown message"}]}}}`),
			nil,
		},
	}
	b := &Bot{logger: slog.Default()}

	sent, err := b.sendDiscordMessage(sender, "channel-1", &discordgo.MessageSend{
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
	if sent == nil || sent.ID != "poll-message" {
		t.Fatalf("expected successful send after fallback, got %#v", sent)
	}
	if sender.attempts != 2 {
		t.Fatalf("expected 2 send attempts, got %d", sender.attempts)
	}
	if sender.data == nil || sender.data.Reference != nil {
		t.Fatalf("expected retry without message reference, got %#v", sender.data)
	}
}
