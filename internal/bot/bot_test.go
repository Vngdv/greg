package bot

import (
	"context"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"

	"greg/internal/openrouter"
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
	session := newSessionWithGuildState("guild-1", []*discordgo.Emoji{}, []*discordgo.Role{
		{ID: "bot-role", Name: "Greg", Managed: true},
		{ID: "other-role", Name: "Other", Managed: false},
	}, []*discordgo.Member{
		{
			User:  botUser,
			Roles: []string{"bot-role"},
		},
	})

	valid := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			GuildID: "guild-1",
			Author:  &discordgo.User{ID: "user-1"},
			Mentions: []*discordgo.User{
				botUser,
			},
		},
	}

	if !shouldHandleMessage(session, valid, botUser) {
		t.Fatal("expected valid guild mention to be handled")
	}

	roleMention := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			GuildID:      "guild-1",
			Author:       &discordgo.User{ID: "user-1"},
			MentionRoles: []string{"bot-role"},
		},
	}
	if !shouldHandleMessage(session, roleMention, botUser) {
		t.Fatal("expected managed bot role mention to be handled")
	}

	otherRoleMention := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			GuildID:      "guild-1",
			Author:       &discordgo.User{ID: "user-1"},
			MentionRoles: []string{"other-role"},
		},
	}
	if shouldHandleMessage(session, otherRoleMention, botUser) {
		t.Fatal("did not expect unrelated role mention to be handled")
	}

	dm := &discordgo.MessageCreate{
		Message: &discordgo.Message{
			Author: &discordgo.User{ID: "user-1"},
			Mentions: []*discordgo.User{
				botUser,
			},
		},
	}
	if shouldHandleMessage(session, dm, botUser) {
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
	if shouldHandleMessage(session, botAuthored, botUser) {
		t.Fatal("did not expect bot-authored message to be handled")
	}
}

func TestBuildContextMessagesIncludesReplyAndMention(t *testing.T) {
	t.Parallel()

	session := newSessionWithGuildEmojis("guild-1", []*discordgo.Emoji{
		{Name: "party", ID: "123"},
	})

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

	msg.GuildID = "guild-1"

	messages, err := b.buildContextMessages(context.Background(), session, msg, "")
	if err != nil {
		t.Fatalf("buildContextMessages returned error: %v", err)
	}

	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(messages))
	}

	if got := messageTextContent(t, messages[1]); !strings.Contains(got, "party => <:party:123>") {
		t.Fatalf("expected emoji context, got %q", got)
	}

	if got, want := messageTextContent(t, messages[2]), "Earlier reply chain message:\nAuthor: alice\nContent: This is the replied-to message."; got != want {
		t.Fatalf("expected replied context %q, got %q", want, got)
	}

	if got, want := messageTextContent(t, messages[3]), "Mention message:\nAuthor: bob\nContent: Hey @greg can you help?"; got != want {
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

	messages, err := b.buildContextMessages(context.Background(), &discordgo.Session{}, msg, "")
	if err != nil {
		t.Fatalf("buildContextMessages returned error: %v", err)
	}

	if len(messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(messages))
	}

	if got, want := messageTextContent(t, messages[1]), "Mention message:\nAuthor: bob\nContent: Hi @greg"; got != want {
		t.Fatalf("expected mention context %q, got %q", want, got)
	}
}

func TestBuildContextMessagesIncludesFullReplyChain(t *testing.T) {
	t.Parallel()

	session := newSessionWithGuildEmojis("guild-1", nil)

	b := &Bot{
		systemPrompt: "You are greg.",
	}

	root := &discordgo.Message{
		ID:      "root",
		Content: "root message",
		Author:  &discordgo.User{Username: "alice"},
	}

	reply := &discordgo.Message{
		ID:      "reply",
		Content: "middle reply",
		Author:  &discordgo.User{Username: "bob"},
		MessageReference: &discordgo.MessageReference{
			MessageID: "root",
		},
		ReferencedMessage: root,
	}

	msg := &discordgo.Message{
		ID:      "mention",
		GuildID: "guild-1",
		Content: "@greg latest reply",
		Author:  &discordgo.User{Username: "carol"},
		MessageReference: &discordgo.MessageReference{
			MessageID: "reply",
		},
		ReferencedMessage: reply,
	}

	messages, err := b.buildContextMessages(context.Background(), session, msg, "")
	if err != nil {
		t.Fatalf("buildContextMessages returned error: %v", err)
	}

	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(messages))
	}

	if got, want := messageTextContent(t, messages[1]), "Earlier reply chain message:\nAuthor: alice\nContent: root message"; got != want {
		t.Fatalf("expected root context %q, got %q", want, got)
	}

	if got, want := messageTextContent(t, messages[2]), "Earlier reply chain message:\nAuthor: bob\nContent: middle reply"; got != want {
		t.Fatalf("expected reply context %q, got %q", want, got)
	}
}

func TestBuildContextMessagesIncludesImageParts(t *testing.T) {
	t.Parallel()

	b := &Bot{
		systemPrompt: "You are greg.",
	}

	msg := &discordgo.Message{
		Content: "Look at this @greg",
		Author:  &discordgo.User{Username: "bob"},
		Attachments: []*discordgo.MessageAttachment{
			{
				URL:         "https://cdn.discordapp.com/test.png",
				Filename:    "test.png",
				ContentType: "image/png",
			},
		},
	}

	messages, err := b.buildContextMessages(context.Background(), &discordgo.Session{}, msg, "")
	if err != nil {
		t.Fatalf("buildContextMessages returned error: %v", err)
	}

	parts, ok := messages[1].Content.([]openrouter.ContentPart)
	if !ok {
		t.Fatalf("expected multipart content, got %T", messages[1].Content)
	}

	if len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %d", len(parts))
	}
	if parts[0].Type != "text" {
		t.Fatalf("expected first part to be text, got %q", parts[0].Type)
	}
	if parts[1].Type != "image_url" {
		t.Fatalf("expected second part to be image_url, got %q", parts[1].Type)
	}
	if parts[1].ImageURL == nil || parts[1].ImageURL.URL != "https://cdn.discordapp.com/test.png" {
		t.Fatalf("unexpected image part: %#v", parts[1].ImageURL)
	}
}

func TestFormatGuildEmojiContext(t *testing.T) {
	t.Parallel()

	got := formatGuildEmojiContext([]*discordgo.Emoji{
		{Name: "wave", ID: "2"},
		{Name: "dance", ID: "1", Animated: true},
	})

	if !strings.Contains(got, "dance => <a:dance:1>") {
		t.Fatalf("expected animated emoji token, got %q", got)
	}
	if !strings.Contains(got, "wave => <:wave:2>") {
		t.Fatalf("expected static emoji token, got %q", got)
	}
	if !strings.Contains(got, "Do not invent custom emoji IDs") {
		t.Fatalf("expected usage guidance, got %q", got)
	}
}

func TestParseCommand(t *testing.T) {
	t.Parallel()

	got := parseCommand("<@123> index this pdf what does it say about pricing?")
	if !got.indexPDF {
		t.Fatal("expected pdf command to be detected")
	}
	if got.queryText != "what does it say about pricing?" {
		t.Fatalf("unexpected pdf query text: %q", got.queryText)
	}

	got = parseCommand("<@&999> remember that my timezone is UTC")
	if !got.remember {
		t.Fatal("expected remember command to be detected")
	}
	if got.rememberText != "that my timezone is UTC" {
		t.Fatalf("unexpected remember text: %q", got.rememberText)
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

func TestCommandRoute(t *testing.T) {
	t.Parallel()

	path, leafOptions := commandRoute([]*discordgo.ApplicationCommandInteractionDataOption{
		{
			Name: "persona",
			Type: discordgo.ApplicationCommandOptionSubCommandGroup,
			Options: []*discordgo.ApplicationCommandInteractionDataOption{
				{
					Name: "switch",
					Type: discordgo.ApplicationCommandOptionSubCommand,
					Options: []*discordgo.ApplicationCommandInteractionDataOption{
						{Name: "name", Type: discordgo.ApplicationCommandOptionString, Value: "Support"},
					},
				},
			},
		},
	})

	if got, want := strings.Join(path, "/"), "persona/switch"; got != want {
		t.Fatalf("expected route %q, got %q", want, got)
	}
	if got := optionStringValue(leafOptions, "name"); got != "Support" {
		t.Fatalf("expected option value %q, got %q", "Support", got)
	}
}

func TestRequireAdminAllowsAdministratorAndOwner(t *testing.T) {
	t.Parallel()

	b := &Bot{ownerID: "owner-1"}

	adminEvent := &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			Member: &discordgo.Member{
				User:        &discordgo.User{ID: "user-1"},
				Permissions: discordgo.PermissionAdministrator,
			},
		},
	}
	if !b.requireAdmin(adminEvent) {
		t.Fatal("expected administrator to pass admin check")
	}

	ownerEvent := &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			Member: &discordgo.Member{
				User:        &discordgo.User{ID: "owner-1"},
				Permissions: 0,
			},
		},
	}
	if !b.requireAdmin(ownerEvent) {
		t.Fatal("expected owner to pass admin check")
	}

	normalEvent := &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			Member: &discordgo.Member{
				User:        &discordgo.User{ID: "user-2"},
				Permissions: 0,
			},
		},
	}
	if b.requireAdmin(normalEvent) {
		t.Fatal("did not expect non-admin to pass admin check")
	}
}

func messageTextContent(t *testing.T, message openrouter.Message) string {
	t.Helper()

	text, ok := message.Content.(string)
	if !ok {
		t.Fatalf("expected string content, got %T", message.Content)
	}

	return text
}

func newSessionWithGuildEmojis(guildID string, emojis []*discordgo.Emoji) *discordgo.Session {
	return newSessionWithGuildState(guildID, emojis, nil, nil)
}

func newSessionWithGuildState(guildID string, emojis []*discordgo.Emoji, roles []*discordgo.Role, members []*discordgo.Member) *discordgo.Session {
	state := discordgo.NewState()
	state.GuildAdd(&discordgo.Guild{
		ID:     guildID,
		Emojis: emojis,
		Roles:  roles,
	})
	for _, member := range members {
		member.GuildID = guildID
		_ = state.MemberAdd(member)
	}

	return &discordgo.Session{State: state}
}
