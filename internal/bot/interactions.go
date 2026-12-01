package bot

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"greg/internal/rag"
)

const (
	gregCommandName          = "greg"
	personaNameOption        = "name"
	personaModalPromptField  = "prompt"
	personaModalNameField    = "name"
	personaModalModelField   = "model"
	ownerGuildSelectLimit    = 25
	ownerDataPageSize        = 5
	ownerSectionOverview     = "overview"
	ownerSectionPersonas     = "personas"
	ownerSectionMemories     = "memories"
	ownerSectionDocuments    = "documents"
	customIDPersonaCreate    = "persona-create"
	customIDPersonaEdit      = "persona-edit"
	customIDOwnerGuildSelect = "owner-guild-select"
	customIDOwnerGuildPage   = "owner-guild-page"
	customIDOwnerSection     = "owner-section"
	customIDOwnerItemPage    = "owner-item-page"
)

var gregDMPermission = false

var gregCommands = []*discordgo.ApplicationCommand{
	{
		Name:         gregCommandName,
		Description:  "Manage greg, inspect status, and browse owner data",
		DMPermission: &gregDMPermission,
		Options: []*discordgo.ApplicationCommandOption{
			{
				Name:        "info",
				Description: "Show bot version, uptime, model, and active persona",
				Type:        discordgo.ApplicationCommandOptionSubCommand,
			},
			{
				Name:        "persona",
				Description: "Manage per-server personas",
				Type:        discordgo.ApplicationCommandOptionSubCommandGroup,
				Options: []*discordgo.ApplicationCommandOption{
					{
						Name:        "list",
						Description: "List the personas configured for this server",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
					},
					{
						Name:        "create",
						Description: "Create a persona from a modal",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
					},
					{
						Name:        "edit",
						Description: "Edit an existing persona prompt",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
						Options: []*discordgo.ApplicationCommandOption{
							{
								Name:        personaNameOption,
								Description: "Persona name",
								Type:        discordgo.ApplicationCommandOptionString,
								Required:    true,
							},
						},
					},
					{
						Name:        "switch",
						Description: "Switch the active persona for this server",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
						Options: []*discordgo.ApplicationCommandOption{
							{
								Name:        personaNameOption,
								Description: "Persona name",
								Type:        discordgo.ApplicationCommandOptionString,
								Required:    true,
							},
						},
					},
					{
						Name:        "reset",
						Description: "Reset this server to the default system prompt",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
					},
				},
			},
			{
				Name:        "owner",
				Description: "Owner-only guild and storage browser",
				Type:        discordgo.ApplicationCommandOptionSubCommandGroup,
				Options: []*discordgo.ApplicationCommandOption{
					{
						Name:        "guilds",
						Description: "List all guilds the bot is currently in",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
					},
					{
						Name:        "data",
						Description: "Browse stored personas, memories, and documents",
						Type:        discordgo.ApplicationCommandOptionSubCommand,
					},
				},
			},
		},
	},
}

type ownerBrowserState struct {
	ViewerID  string
	GuildPage int
	GuildID   string
	Section   string
	ItemPage  int
}

func (b *Bot) registerCommands() error {
	if b.session == nil || b.session.State == nil || b.session.State.User == nil {
		return fmt.Errorf("discord state user unavailable during command registration")
	}

	_, err := b.session.ApplicationCommandBulkOverwrite(b.session.State.User.ID, "", gregCommands)
	if err != nil {
		return fmt.Errorf("register slash commands: %w", err)
	}
	return nil
}

func (b *Bot) onInteractionCreate(s *discordgo.Session, event *discordgo.InteractionCreate) {
	if event == nil || event.Interaction == nil {
		return
	}

	b.logger.Debug("received discord interaction",
		"type", int(event.Type),
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"user_id", interactionUserID(event),
	)

	switch event.Type {
	case discordgo.InteractionApplicationCommand:
		b.handleApplicationCommand(s, event)
	case discordgo.InteractionModalSubmit:
		b.handleModalSubmit(s, event)
	case discordgo.InteractionMessageComponent:
		b.handleMessageComponent(s, event)
	}
}

func (b *Bot) handleApplicationCommand(s *discordgo.Session, event *discordgo.InteractionCreate) {
	data := event.ApplicationCommandData()
	if data.Name != gregCommandName {
		return
	}

	path, leafOptions := commandRoute(data.Options)
	b.logger.Info("handling slash command",
		"guild_id", event.GuildID,
		"channel_id", event.ChannelID,
		"user_id", interactionUserID(event),
		"route", strings.Join(path, "/"),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch strings.Join(path, "/") {
	case "info":
		b.respondInfo(ctx, s, event)
	case "persona/list":
		if !b.requireAdmin(event) {
			b.replyEphemeralAccessDenied(event)
			return
		}
		b.respondPersonaList(ctx, event)
	case "persona/create":
		if !b.requireAdmin(event) {
			b.replyEphemeralAccessDenied(event)
			return
		}
		b.openPersonaCreateModal(event)
	case "persona/edit":
		if !b.requireAdmin(event) {
			b.replyEphemeralAccessDenied(event)
			return
		}
		b.openPersonaEditModal(ctx, event, optionStringValue(leafOptions, personaNameOption))
	case "persona/switch":
		if !b.requireAdmin(event) {
			b.replyEphemeralAccessDenied(event)
			return
		}
		b.switchPersona(ctx, event, optionStringValue(leafOptions, personaNameOption))
	case "persona/reset":
		if !b.requireAdmin(event) {
			b.replyEphemeralAccessDenied(event)
			return
		}
		b.resetPersona(ctx, event)
	case "owner/guilds":
		if !b.requireOwner(event) {
			b.replyEphemeralOwnerDenied(event)
			return
		}
		b.respondOwnerGuilds(ctx, s, event)
	case "owner/data":
		if !b.requireOwner(event) {
			b.replyEphemeralOwnerDenied(event)
			return
		}
		b.respondOwnerDataBrowser(ctx, s, event)
	default:
		b.replyEphemeral(event, "Unknown greg command.")
	}
}

func (b *Bot) handleModalSubmit(_ *discordgo.Session, event *discordgo.InteractionCreate) {
	data := event.ModalSubmitData()
	parts := strings.Split(data.CustomID, "|")
	if len(parts) < 3 {
		return
	}

	userID := interactionUserID(event)
	if userID == "" || parts[2] != userID {
		_ = b.replyEphemeral(event, "That modal was opened for someone else.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	switch parts[0] {
	case customIDPersonaCreate:
		if len(parts) < 3 {
			_ = b.replyEphemeral(event, "That persona form is invalid.")
			return
		}
		guildID := parts[1]
		name := modalTextValue(data, personaModalNameField)
		prompt := modalTextValue(data, personaModalPromptField)
		model := modalTextValue(data, personaModalModelField)
		persona, created, err := b.memory.SavePersona(ctx, guildID, name, prompt, model)
		if err != nil {
			b.logger.Error("save persona", "guild_id", guildID, "error", err)
			_ = b.replyEphemeral(event, "I couldn't save that persona.")
			return
		}

		message := fmt.Sprintf("Created persona `%s` using model `%s`.", persona.Name, personaModelLabel(persona.Model, b.model))
		if !created {
			message = fmt.Sprintf("Updated persona `%s` using model `%s`.", persona.Name, personaModelLabel(persona.Model, b.model))
		}
		_ = b.replyEphemeral(event, message)
	case customIDPersonaEdit:
		if len(parts) < 4 {
			_ = b.replyEphemeral(event, "That persona form is invalid.")
			return
		}
		guildID := parts[1]
		personaID, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil {
			_ = b.replyEphemeral(event, "That persona form is invalid.")
			return
		}

		persona, err := b.memory.UpdatePersonaPrompt(ctx, guildID, personaID, modalTextValue(data, personaModalPromptField), modalTextValue(data, personaModalModelField))
		if err != nil {
			b.logger.Error("update persona prompt", "guild_id", guildID, "persona_id", personaID, "error", err)
			_ = b.replyEphemeral(event, "I couldn't update that persona.")
			return
		}
		_ = b.replyEphemeral(event, fmt.Sprintf("Updated persona `%s` using model `%s`.", persona.Name, personaModelLabel(persona.Model, b.model)))
	}
}

func (b *Bot) handleMessageComponent(s *discordgo.Session, event *discordgo.InteractionCreate) {
	data := event.MessageComponentData()
	parts := strings.Split(data.CustomID, "|")
	if len(parts) < 2 {
		return
	}

	if parts[0] == customIDHistoryConsent {
		b.handleHistoryConsentComponent(s, event, parts)
		return
	}

	state, ok := parseOwnerBrowserState(parts)
	if !ok {
		return
	}

	if !b.requireOwner(event) || state.ViewerID != interactionUserID(event) {
		_ = b.replyEphemeral(event, "This owner browser belongs to another user.")
		return
	}

	switch parts[0] {
	case customIDOwnerGuildSelect:
		if len(data.Values) > 0 {
			state.GuildID = data.Values[0]
		}
		state.Section = ownerSectionOverview
		state.ItemPage = 0
	case customIDOwnerGuildPage:
		delta, err := strconv.Atoi(parts[len(parts)-1])
		if err != nil {
			_ = b.replyEphemeral(event, "That owner browser action is invalid.")
			return
		}
		state.GuildPage += delta
		if state.GuildPage < 0 {
			state.GuildPage = 0
		}
	case customIDOwnerSection:
		if len(parts) < 6 {
			_ = b.replyEphemeral(event, "That owner browser action is invalid.")
			return
		}
		state.Section = parts[5]
		state.ItemPage = 0
	case customIDOwnerItemPage:
		delta, err := strconv.Atoi(parts[len(parts)-1])
		if err != nil {
			_ = b.replyEphemeral(event, "That owner browser action is invalid.")
			return
		}
		state.ItemPage += delta
		if state.ItemPage < 0 {
			state.ItemPage = 0
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	content, components, err := b.renderOwnerBrowser(ctx, s, state)
	if err != nil {
		b.logger.Error("render owner browser", "error", err)
		_ = b.replyEphemeral(event, "I couldn't load the owner browser.")
		return
	}

	_ = s.InteractionRespond(event.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    content,
			Components: components,
		},
	})
}

func (b *Bot) handleHistoryConsentComponent(s *discordgo.Session, event *discordgo.InteractionCreate, parts []string) {
	if len(parts) < 3 {
		_ = b.replyEphemeral(event, "That history request is invalid.")
		return
	}

	var decision string
	switch parts[1] {
	case historyConsentAllowAction:
		decision = "approved"
	case historyConsentSkipAction:
		decision = "denied"
	default:
		_ = b.replyEphemeral(event, "That history request action is invalid.")
		return
	}

	pending, status := b.takePendingHistoryConsentForUser(parts[2], interactionUserID(event))
	switch status {
	case "missing":
		_ = b.replyEphemeral(event, "That history request has already expired or been handled.")
		return
	case "forbidden":
		_ = b.replyEphemeral(event, "This history request belongs to another user.")
		return
	}

	content := historyConsentResolvedContent(decision, pending)
	if err := s.InteractionRespond(event.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    content,
			Components: []discordgo.MessageComponent{},
		},
	}); err != nil {
		b.logger.Error("update history consent prompt", "message_id", parts[2], "error", err)
	}

	go b.resumePendingHistoryRequest(pending, decision)
}

func (b *Bot) respondInfo(ctx context.Context, _ *discordgo.Session, event *discordgo.InteractionCreate) {
	prompt, model, persona, err := b.resolvePersonaConfig(ctx, event.GuildID)
	if err != nil {
		b.logger.Error("resolve persona config for info", "guild_id", event.GuildID, "error", err)
		_ = b.replyEphemeral(event, "I couldn't load the current persona info.")
		return
	}

	personaName := "default"
	if persona != nil && strings.TrimSpace(persona.Name) != "" {
		personaName = persona.Name
	}

	content := strings.Join([]string{
		fmt.Sprintf("Version: `%s`", b.version),
		fmt.Sprintf("Uptime: `%s`", humanizeDuration(time.Since(b.startedAt))),
		fmt.Sprintf("Model: `%s`", model),
		fmt.Sprintf("Active persona: `%s`", personaName),
		fmt.Sprintf("Prompt preview: %s", inlinePreview(prompt, 140)),
	}, "\n")

	_ = b.replyEphemeral(event, content)
}

func (b *Bot) respondPersonaList(ctx context.Context, event *discordgo.InteractionCreate) {
	personas, err := b.memory.ListPersonas(ctx, event.GuildID)
	if err != nil {
		b.logger.Error("list personas", "guild_id", event.GuildID, "error", err)
		_ = b.replyEphemeral(event, "I couldn't load personas for this server.")
		return
	}

	if len(personas) == 0 {
		_ = b.replyEphemeral(event, "No custom personas are configured for this server. `/greg persona create` will open a modal with the default prompt prefilled.")
		return
	}

	lines := []string{"Server personas:"}
	for _, persona := range personas {
		prefix := "-"
		if persona.IsActive {
			prefix = "*"
		}
		lines = append(lines, fmt.Sprintf("%s `%s` model=`%s` - %s", prefix, persona.Name, personaModelLabel(persona.Model, b.model), inlinePreview(persona.Prompt, 90)))
	}
	_ = b.replyEphemeral(event, strings.Join(lines, "\n"))
}

func (b *Bot) openPersonaCreateModal(event *discordgo.InteractionCreate) {
	userID := interactionUserID(event)
	if userID == "" {
		_ = b.replyEphemeral(event, "I couldn't identify the requesting user.")
		return
	}

	_ = b.session.InteractionRespond(event.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: strings.Join([]string{customIDPersonaCreate, event.GuildID, userID}, "|"),
			Title:    "Create Persona",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    personaModalNameField,
							Label:       "Persona name",
							Style:       discordgo.TextInputShort,
							Required:    true,
							MaxLength:   80,
							Placeholder: "Support, Analyst, Friendly, Minimal...",
						},
					},
				},
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    personaModalPromptField,
							Label:       "System prompt override",
							Style:       discordgo.TextInputParagraph,
							Required:    true,
							MaxLength:   4000,
							Value:       b.systemPrompt,
							Placeholder: "Describe how greg should behave in this server persona.",
						},
					},
				},
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    personaModalModelField,
							Label:       "Base model override",
							Style:       discordgo.TextInputShort,
							Required:    false,
							MaxLength:   120,
							Placeholder: "Leave blank to use " + truncate(b.model, 60),
						},
					},
				},
			},
		},
	})
}

func (b *Bot) openPersonaEditModal(ctx context.Context, event *discordgo.InteractionCreate, personaName string) {
	persona := findPersonaByName(ctx, b.memory, event.GuildID, personaName)
	if persona == nil {
		_ = b.replyEphemeral(event, fmt.Sprintf("I couldn't find a persona named `%s`.", strings.TrimSpace(personaName)))
		return
	}

	userID := interactionUserID(event)
	if userID == "" {
		_ = b.replyEphemeral(event, "I couldn't identify the requesting user.")
		return
	}

	_ = b.session.InteractionRespond(event.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: strings.Join([]string{customIDPersonaEdit, event.GuildID, userID, strconv.FormatInt(persona.ID, 10)}, "|"),
			Title:    "Edit Persona",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    personaModalPromptField,
							Label:       "System prompt override for " + persona.Name,
							Style:       discordgo.TextInputParagraph,
							Required:    true,
							MaxLength:   4000,
							Value:       persona.Prompt,
							Placeholder: "Describe how greg should behave in this server persona.",
						},
					},
				},
				discordgo.ActionsRow{
					Components: []discordgo.MessageComponent{
						discordgo.TextInput{
							CustomID:    personaModalModelField,
							Label:       "Base model override",
							Style:       discordgo.TextInputShort,
							Required:    false,
							MaxLength:   120,
							Value:       persona.Model,
							Placeholder: "Leave blank to use " + truncate(b.model, 60),
						},
					},
				},
			},
		},
	})
}

func (b *Bot) switchPersona(ctx context.Context, event *discordgo.InteractionCreate, personaName string) {
	persona, err := b.memory.SetActivePersona(ctx, event.GuildID, personaName)
	if errorsIsNotFound(err) {
		_ = b.replyEphemeral(event, fmt.Sprintf("I couldn't find a persona named `%s`.", strings.TrimSpace(personaName)))
		return
	}
	if err != nil {
		b.logger.Error("switch persona", "guild_id", event.GuildID, "error", err)
		_ = b.replyEphemeral(event, "I couldn't switch personas.")
		return
	}
	_ = b.replyEphemeral(event, fmt.Sprintf("Switched this server to persona `%s` using model `%s`.", persona.Name, personaModelLabel(persona.Model, b.model)))
}

func (b *Bot) resetPersona(ctx context.Context, event *discordgo.InteractionCreate) {
	if err := b.memory.ResetActivePersona(ctx, event.GuildID); err != nil {
		b.logger.Error("reset persona", "guild_id", event.GuildID, "error", err)
		_ = b.replyEphemeral(event, "I couldn't reset the active persona.")
		return
	}
	_ = b.replyEphemeral(event, "Reset this server to the default system prompt.")
}

func (b *Bot) respondOwnerGuilds(ctx context.Context, s *discordgo.Session, event *discordgo.InteractionCreate) {
	guilds := listCurrentGuilds(s)
	if len(guilds) == 0 {
		_ = b.replyEphemeral(event, "The bot is not in any guilds right now.")
		return
	}

	lines := []string{fmt.Sprintf("Current guilds: %d", len(guilds))}
	for _, guild := range guilds {
		summary, err := b.memory.GuildDataSummary(ctx, guild.ID)
		if err != nil {
			b.logger.Debug("guild summary failed", "guild_id", guild.ID, "error", err)
			lines = append(lines, fmt.Sprintf("- `%s` (%s)", guild.Name, guild.ID))
			continue
		}
		lines = append(lines, fmt.Sprintf("- `%s` (%s) personas=%d memories=%d documents=%d", guild.Name, guild.ID, summary.PersonaCount, summary.MemoryCount, summary.DocumentCount))
	}

	content := strings.Join(lines, "\n")
	if len(content) > discordMessageLimit {
		content = content[:discordMessageLimit-30] + "\n...truncated..."
	}
	_ = b.replyEphemeral(event, content)
}

func (b *Bot) respondOwnerDataBrowser(ctx context.Context, s *discordgo.Session, event *discordgo.InteractionCreate) {
	state := ownerBrowserState{
		ViewerID: interactionUserID(event),
		Section:  ownerSectionOverview,
	}

	content, components, err := b.renderOwnerBrowser(ctx, s, state)
	if err != nil {
		b.logger.Error("render owner browser", "error", err)
		_ = b.replyEphemeral(event, "I couldn't open the owner browser.")
		return
	}

	_ = s.InteractionRespond(event.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content:    content,
			Flags:      discordgo.MessageFlagsEphemeral,
			Components: components,
		},
	})
}

func (b *Bot) renderOwnerBrowser(ctx context.Context, s *discordgo.Session, state ownerBrowserState) (string, []discordgo.MessageComponent, error) {
	guilds := listCurrentGuilds(s)
	if len(guilds) == 0 {
		return "The bot is not in any guilds right now.", nil, nil
	}

	maxGuildPage := maxPage(len(guilds), ownerGuildSelectLimit)
	if state.GuildPage > maxGuildPage {
		state.GuildPage = maxGuildPage
	}

	if state.Section == "" {
		state.Section = ownerSectionOverview
	}

	start := state.GuildPage * ownerGuildSelectLimit
	end := start + ownerGuildSelectLimit
	if end > len(guilds) {
		end = len(guilds)
	}
	pageGuilds := guilds[start:end]

	selectedGuild := findGuildByID(guilds, state.GuildID)
	if selectedGuild == nil && len(pageGuilds) > 0 {
		selectedGuild = pageGuilds[0]
		state.GuildID = selectedGuild.ID
	}

	if selectedGuild != nil {
		switch state.Section {
		case ownerSectionPersonas:
			personas, err := b.memory.ListPersonas(ctx, selectedGuild.ID)
			if err == nil && state.ItemPage > maxPage(len(personas), ownerDataPageSize) {
				state.ItemPage = maxPage(len(personas), ownerDataPageSize)
			}
		case ownerSectionMemories:
			_, total, err := b.memory.ListStoredMemories(ctx, selectedGuild.ID, state.ItemPage*ownerDataPageSize, ownerDataPageSize)
			if err == nil && state.ItemPage > maxPage(total, ownerDataPageSize) {
				state.ItemPage = maxPage(total, ownerDataPageSize)
			}
		case ownerSectionDocuments:
			_, total, err := b.memory.ListStoredDocuments(ctx, selectedGuild.ID, state.ItemPage*ownerDataPageSize, ownerDataPageSize)
			if err == nil && state.ItemPage > maxPage(total, ownerDataPageSize) {
				state.ItemPage = maxPage(total, ownerDataPageSize)
			}
		}
	}

	content := b.renderOwnerBrowserContent(ctx, state, selectedGuild)
	components := b.renderOwnerBrowserComponents(ctx, state, pageGuilds, len(guilds))
	return content, components, nil
}

func (b *Bot) renderOwnerBrowserContent(ctx context.Context, state ownerBrowserState, guild *discordgo.Guild) string {
	lines := []string{"Owner browser"}
	lines = append(lines, fmt.Sprintf("Guild page: %d", state.GuildPage+1))
	if guild == nil {
		lines = append(lines, "Select a guild to inspect stored data.")
		return strings.Join(lines, "\n")
	}

	lines = append(lines, fmt.Sprintf("Guild: `%s` (%s)", guild.Name, guild.ID))
	summary, err := b.memory.GuildDataSummary(ctx, guild.ID)
	if err != nil {
		lines = append(lines, "I couldn't load the guild summary.")
		return strings.Join(lines, "\n")
	}

	lines = append(lines, fmt.Sprintf("Active persona: %s", emptyFallback(summary.ActivePersonaName, "default")))
	lines = append(lines, fmt.Sprintf("Stored personas: %d", summary.PersonaCount))
	lines = append(lines, fmt.Sprintf("Stored memories: %d", summary.MemoryCount))
	lines = append(lines, fmt.Sprintf("Stored documents: %d", summary.DocumentCount))

	switch state.Section {
	case ownerSectionPersonas:
		lines = append(lines, "")
		lines = append(lines, "Personas:")
		personas, err := b.memory.ListPersonas(ctx, guild.ID)
		if err != nil {
			lines = append(lines, "I couldn't load personas.")
			break
		}
		lines = append(lines, fmt.Sprintf("Page %d of %d", state.ItemPage+1, maxPage(len(personas), ownerDataPageSize)+1))
		if len(personas) == 0 {
			lines = append(lines, "- none")
			break
		}
		start := state.ItemPage * ownerDataPageSize
		if start > len(personas) {
			start = len(personas)
		}
		end := start + ownerDataPageSize
		if end > len(personas) {
			end = len(personas)
		}
		for _, persona := range personas[start:end] {
			prefix := "-"
			if persona.IsActive {
				prefix = "*"
			}
			lines = append(lines, fmt.Sprintf("%s `%s` model=`%s` - %s", prefix, persona.Name, personaModelLabel(persona.Model, b.model), inlinePreview(persona.Prompt, 90)))
		}
	case ownerSectionMemories:
		lines = append(lines, "")
		lines = append(lines, "Memories:")
		offset := state.ItemPage * ownerDataPageSize
		memories, total, err := b.memory.ListStoredMemories(ctx, guild.ID, offset, ownerDataPageSize)
		if err != nil {
			lines = append(lines, "I couldn't load memories.")
			break
		}
		lines = append(lines, fmt.Sprintf("Page %d of %d", state.ItemPage+1, maxPage(total, ownerDataPageSize)+1))
		if len(memories) == 0 {
			lines = append(lines, "- none")
			break
		}
		for _, memory := range memories {
			kind := "auto"
			if memory.Explicit {
				kind = "explicit"
			}
			lines = append(lines, fmt.Sprintf("- [%s] #%d %s", kind, memory.ID, inlinePreview(memory.Content, 110)))
		}
	case ownerSectionDocuments:
		lines = append(lines, "")
		lines = append(lines, "Documents:")
		offset := state.ItemPage * ownerDataPageSize
		documents, total, err := b.memory.ListStoredDocuments(ctx, guild.ID, offset, ownerDataPageSize)
		if err != nil {
			lines = append(lines, "I couldn't load documents.")
			break
		}
		lines = append(lines, fmt.Sprintf("Page %d of %d", state.ItemPage+1, maxPage(total, ownerDataPageSize)+1))
		if len(documents) == 0 {
			lines = append(lines, "- none")
			break
		}
		for _, document := range documents {
			lines = append(lines, fmt.Sprintf("- #%d `%s` chunks=%d sha=%s", document.ID, document.Title, document.ChunkCount, inlinePreview(document.SHA256, 18)))
		}
	default:
		lines = append(lines, "")
		lines = append(lines, "Overview:")
		lines = append(lines, fmt.Sprintf("- Active persona: %s", emptyFallback(summary.ActivePersonaName, "default")))
		lines = append(lines, fmt.Sprintf("- Personas: %d", summary.PersonaCount))
		lines = append(lines, fmt.Sprintf("- Memories: %d", summary.MemoryCount))
		lines = append(lines, fmt.Sprintf("- Documents: %d", summary.DocumentCount))
		lines = append(lines, fmt.Sprintf("- Chunks: %d", summary.DocumentChunkCount))
	}

	return strings.Join(lines, "\n")
}

func (b *Bot) renderOwnerBrowserComponents(ctx context.Context, state ownerBrowserState, pageGuilds []*discordgo.Guild, totalGuilds int) []discordgo.MessageComponent {
	var guildOptions []discordgo.SelectMenuOption
	for _, guild := range pageGuilds {
		guildOptions = append(guildOptions, discordgo.SelectMenuOption{
			Label:       truncate(guild.Name, 100),
			Value:       guild.ID,
			Description: truncate(guild.ID, 100),
			Default:     guild.ID == state.GuildID,
		})
	}

	components := []discordgo.MessageComponent{
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.SelectMenu{
					CustomID:    buildOwnerCustomID(customIDOwnerGuildSelect, state, 0),
					Placeholder: "Select a guild",
					Options:     guildOptions,
				},
			},
		},
		discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.Button{
					Label:    "Prev Guilds",
					Style:    discordgo.SecondaryButton,
					CustomID: buildOwnerCustomID(customIDOwnerGuildPage, state, -1),
					Disabled: state.GuildPage == 0,
				},
				discordgo.Button{
					Label:    "Next Guilds",
					Style:    discordgo.SecondaryButton,
					CustomID: buildOwnerCustomID(customIDOwnerGuildPage, state, 1),
					Disabled: state.GuildPage >= maxPage(totalGuilds, ownerGuildSelectLimit),
				},
			},
		},
	}

	if state.GuildID == "" {
		return components
	}

	components = append(components, discordgo.ActionsRow{
		Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Overview",
				Style:    sectionButtonStyle(state.Section == ownerSectionOverview),
				CustomID: buildOwnerSectionCustomID(state, ownerSectionOverview),
			},
			discordgo.Button{
				Label:    "Personas",
				Style:    sectionButtonStyle(state.Section == ownerSectionPersonas),
				CustomID: buildOwnerSectionCustomID(state, ownerSectionPersonas),
			},
			discordgo.Button{
				Label:    "Memories",
				Style:    sectionButtonStyle(state.Section == ownerSectionMemories),
				CustomID: buildOwnerSectionCustomID(state, ownerSectionMemories),
			},
			discordgo.Button{
				Label:    "Documents",
				Style:    sectionButtonStyle(state.Section == ownerSectionDocuments),
				CustomID: buildOwnerSectionCustomID(state, ownerSectionDocuments),
			},
		},
	})

	if state.Section == ownerSectionPersonas || state.Section == ownerSectionMemories || state.Section == ownerSectionDocuments {
		total := 0
		if state.Section == ownerSectionPersonas {
			personas, _ := b.memory.ListPersonas(ctx, state.GuildID)
			total = len(personas)
		} else if state.Section == ownerSectionMemories {
			_, total, _ = b.memory.ListStoredMemories(ctx, state.GuildID, state.ItemPage*ownerDataPageSize, ownerDataPageSize)
		} else {
			_, total, _ = b.memory.ListStoredDocuments(ctx, state.GuildID, state.ItemPage*ownerDataPageSize, ownerDataPageSize)
		}
		components = append(components, discordgo.ActionsRow{
			Components: []discordgo.MessageComponent{
				discordgo.Button{
					Label:    "Prev Page",
					Style:    discordgo.SecondaryButton,
					CustomID: buildOwnerCustomID(customIDOwnerItemPage, state, -1),
					Disabled: state.ItemPage == 0,
				},
				discordgo.Button{
					Label:    "Next Page",
					Style:    discordgo.SecondaryButton,
					CustomID: buildOwnerCustomID(customIDOwnerItemPage, state, 1),
					Disabled: state.ItemPage >= maxPage(total, ownerDataPageSize),
				},
			},
		})
	}

	return components
}

func (b *Bot) requireAdmin(event *discordgo.InteractionCreate) bool {
	if b.requireOwner(event) {
		return true
	}
	if event == nil || event.Member == nil {
		return false
	}
	return event.Member.Permissions&discordgo.PermissionAdministrator != 0
}

func (b *Bot) requireOwner(event *discordgo.InteractionCreate) bool {
	if b.ownerID == "" {
		// No owner configured: owner-only commands stay disabled.
		return false
	}
	return interactionUserID(event) == b.ownerID
}

func (b *Bot) replyEphemeralAccessDenied(event *discordgo.InteractionCreate) {
	_ = b.replyEphemeral(event, "This command requires the Discord Administrator permission in this server.")
}

func (b *Bot) replyEphemeralOwnerDenied(event *discordgo.InteractionCreate) {
	_ = b.replyEphemeral(event, "This command is only available to the configured bot owner.")
}

func (b *Bot) replyEphemeral(event *discordgo.InteractionCreate, content string) error {
	return b.session.InteractionRespond(event.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func commandRoute(options []*discordgo.ApplicationCommandInteractionDataOption) ([]string, []*discordgo.ApplicationCommandInteractionDataOption) {
	var path []string
	current := options
	for len(current) > 0 {
		option := current[0]
		if option.Type != discordgo.ApplicationCommandOptionSubCommand && option.Type != discordgo.ApplicationCommandOptionSubCommandGroup {
			break
		}
		path = append(path, option.Name)
		current = option.Options
		if option.Type == discordgo.ApplicationCommandOptionSubCommand {
			return path, current
		}
	}
	return path, current
}

func optionStringValue(options []*discordgo.ApplicationCommandInteractionDataOption, name string) string {
	for _, option := range options {
		if option != nil && option.Name == name {
			return option.StringValue()
		}
	}
	return ""
}

func modalTextValue(data discordgo.ModalSubmitInteractionData, fieldID string) string {
	for _, component := range data.Components {
		row, ok := component.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, inner := range row.Components {
			input, ok := inner.(*discordgo.TextInput)
			if ok && input.CustomID == fieldID {
				return strings.TrimSpace(input.Value)
			}
		}
	}
	return ""
}

func findPersonaByName(ctx context.Context, store memoryStore, guildID, name string) *rag.Persona {
	personas, err := store.ListPersonas(ctx, guildID)
	if err != nil {
		return nil
	}

	normalized := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(name)), " "))
	for i := range personas {
		if strings.ToLower(strings.Join(strings.Fields(personas[i].Name), " ")) == normalized {
			return &personas[i]
		}
	}
	return nil
}

func listCurrentGuilds(s *discordgo.Session) []*discordgo.Guild {
	if s == nil || s.State == nil {
		return nil
	}

	var guilds []*discordgo.Guild
	for _, guild := range s.State.Guilds {
		if guild != nil {
			guilds = append(guilds, guild)
		}
	}
	sort.Slice(guilds, func(i, j int) bool {
		left := strings.ToLower(guilds[i].Name)
		right := strings.ToLower(guilds[j].Name)
		if left == right {
			return guilds[i].ID < guilds[j].ID
		}
		return left < right
	})
	return guilds
}

func findGuildByID(guilds []*discordgo.Guild, guildID string) *discordgo.Guild {
	for _, guild := range guilds {
		if guild != nil && guild.ID == guildID {
			return guild
		}
	}
	return nil
}

func interactionUserID(event *discordgo.InteractionCreate) string {
	if event == nil {
		return ""
	}
	if event.Member != nil && event.Member.User != nil {
		return event.Member.User.ID
	}
	if event.User != nil {
		return event.User.ID
	}
	return ""
}

func humanizeDuration(duration time.Duration) string {
	if duration < time.Minute {
		return duration.Round(time.Second).String()
	}
	if duration < time.Hour {
		return duration.Round(time.Minute).String()
	}
	return duration.Round(time.Minute).String()
}

func inlinePreview(text string, limit int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	return truncate(clean, limit)
}

func truncate(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

func emptyFallback(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func personaModelLabel(override, fallback string) string {
	override = strings.TrimSpace(override)
	if override != "" {
		return override
	}
	return strings.TrimSpace(fallback)
}

func maxPage(total, pageSize int) int {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := (total - 1) / pageSize
	if pages < 0 {
		return 0
	}
	return pages
}

func sectionButtonStyle(active bool) discordgo.ButtonStyle {
	if active {
		return discordgo.PrimaryButton
	}
	return discordgo.SecondaryButton
}

func buildOwnerCustomID(action string, state ownerBrowserState, delta int) string {
	return strings.Join([]string{
		action,
		state.ViewerID,
		strconv.Itoa(state.GuildPage),
		state.GuildID,
		state.Section,
		strconv.Itoa(state.ItemPage),
		strconv.Itoa(delta),
	}, "|")
}

func buildOwnerSectionCustomID(state ownerBrowserState, section string) string {
	return strings.Join([]string{
		customIDOwnerSection,
		state.ViewerID,
		strconv.Itoa(state.GuildPage),
		state.GuildID,
		strconv.Itoa(state.ItemPage),
		section,
	}, "|")
}

func parseOwnerBrowserState(parts []string) (ownerBrowserState, bool) {
	if len(parts) < 6 {
		return ownerBrowserState{}, false
	}

	guildPage, err := strconv.Atoi(parts[2])
	if err != nil {
		return ownerBrowserState{}, false
	}

	itemPageIndex := 5
	section := parts[4]
	if parts[0] == customIDOwnerSection {
		itemPageIndex = 4
		section = parts[5]
	}
	itemPage, err := strconv.Atoi(parts[itemPageIndex])
	if err != nil {
		itemPage = 0
	}

	return ownerBrowserState{
		ViewerID:  parts[1],
		GuildPage: guildPage,
		GuildID:   parts[3],
		Section:   section,
		ItemPage:  itemPage,
	}, true
}

func errorsIsNotFound(err error) bool {
	return err != nil && err == sql.ErrNoRows
}
