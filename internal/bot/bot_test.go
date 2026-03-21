package bot

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestMentionsUser(t *testing.T) {
	t.Parallel()

	msg := &discordgo.Message{
		Mentions: []*discordgo.User{
			{ID: "123"},
			{ID: "456"},
		},
	}

	if !mentionsUser(msg, "456") {
		t.Fatal("expected mention to be detected")
	}
	if mentionsUser(msg, "789") {
		t.Fatal("did not expect mention to be detected")
	}
}

func TestShouldHandleMessage(t *testing.T) {
	t.Parallel()

	botUser := &discordgo.User{ID: "greg-id"}

	valid := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			GuildID: "guild-1",
			Author:  &discordgo.User{ID: "user-1"},
			Mentions: []*discordgo.User{
				botUser,
			},
		},
	}

	if !shouldHandleMessage(valid, botUser) {
		t.Fatal("expected valid guild mention to be handled")
	}

	dm := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Author: &discordgo.User{ID: "user-1"},
			Mentions: []*discordgo.User{
				botUser,
			},
		},
	}
	if shouldHandleMessage(dm, botUser) {
		t.Fatal("did not expect DM to be handled")
	}

	botAuthored := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			GuildID: "guild-1",
			Author:  &discordgo.User{ID: "user-1", Bot: true},
			Mentions: []*discordgo.User{
				botUser,
			},
		},
	}
	if shouldHandleMessage(botAuthored, botUser) {
		t.Fatal("did not expect bot-authored message to be handled")
	}
}

func TestBuildContextMessagesIncludesReplyAndMention(t *testing.T) {
	t.Parallel()

	b := &Bot{
		systemPrompt: "You are greg.",
	}

	reply := &discordgo.Message{
		Content: "This is the replied-to message.",
		Author:  &discordgo.User{Username: "alice"},
	}

	msg := &discordgo.Message{
		Content: "Hey @greg can you help?",
		Author:  &discordgo.User{Username: "bob"},
		MessageReference: &discordgo.MessageReference{
			MessageID: "reply-1",
		},
		ReferencedMessage: reply,
	}

	messages, err := b.buildContextMessages(&discordgo.Session{}, msg)
	if err != nil {
		t.Fatalf("buildContextMessages returned error: %v", err)
	}

	if len(messages) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(messages))
	}

	if got, want := messages[1].Content, "Replied-to message:\nAuthor: alice\nContent: This is the replied-to message."; got != want {
		t.Fatalf("expected replied context %q, got %q", want, got)
	}

	if got, want := messages[2].Content, "Mention message:\nAuthor: bob\nContent: Hey @greg can you help?"; got != want {
		t.Fatalf("expected mention context %q, got %q", want, got)
	}
}

func TestBuildContextMessagesWithoutReplyUsesMentionOnly(t *testing.T) {
	t.Parallel()

	b := &Bot{
		systemPrompt: "You are greg.",
	}

	msg := &discordgo.Message{
		Content: "Hi @greg",
		Author:  &discordgo.User{Username: "bob"},
	}

	messages, err := b.buildContextMessages(&discordgo.Session{}, msg)
	if err != nil {
		t.Fatalf("buildContextMessages returned error: %v", err)
	}

	if len(messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(messages))
	}

	if got, want := messages[1].Content, "Mention message:\nAuthor: bob\nContent: Hi @greg"; got != want {
		t.Fatalf("expected mention context %q, got %q", want, got)
	}
}

func TestSplitDiscordMessage(t *testing.T) {
	t.Parallel()

	long := ""
	for i := 0; i < 2105; i++ {
		long += "a"
	}

	chunks := splitDiscordMessage(long)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(chunks))
	}
	if len(chunks[0]) > discordMessageLimit {
		t.Fatalf("expected first chunk <= %d chars, got %d", discordMessageLimit, len(chunks[0]))
	}
}
