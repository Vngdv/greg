# greg

**A Discord bot in Go that answers through OpenRouter. It has per-server memory, PDF retrieval (RAG), configurable personas and tool calling.**

greg stays quiet until someone mentions it. Then it builds a context from the Discord conversation (reply chain, images, server emojis), adds relevant long-term memories and PDF passages from a local SQLite vector store, and asks an OpenRouter model for an answer. The model can call tools, for example to create a Discord poll or, after the user agrees, to read recent channel history.

![greg saves a fact to long-term memory, then answers from it and creates a native Discord poll through tool calling](docs/screenshots/memory-and-poll.png)

## Features

- **Mention-only:** replies only when the bot user or its managed role is mentioned in a server channel. It ignores DMs and other bots.
- **Conversation context:** follows the full reply chain in order, attaches images from attachments and embeds (multimodal input), and gives the model the server's custom emojis so replies use valid emoji tokens.
- **Long-term memory:** `@greg remember …` stores a memory explicitly. After normal conversations, an LLM classifier decides whether something is a lasting fact worth keeping (strict JSON output: `should_store`, `memory_text`, `reason`).
- **PDF RAG:** `@greg index this pdf` with a PDF attached downloads it, extracts the text, splits it into overlapping chunks, embeds them through OpenRouter and stores them per server. When answering, memories and chunks are ranked by cosine similarity and the top-K are added to the prompt.
- **Tool calling (up to 4 rounds per request):**
  - `create_discord_poll` creates a native Discord poll when the user explicitly asks for one.
  - `get_recent_channel_history` reads up to 20 recent channel messages, but only after the user clicks *Allow history* (consent times out after 30 s).
- **Personas:** `/greg persona list|create|edit|switch|reset` manages a system prompt per server, optionally with its own model. Create and edit use Discord modals.
- **Web search:** turns on OpenRouter's web plugin automatically for `x-ai/grok-*` models. Can be switched on or off.
- **Operations:** `/greg info` shows version, uptime, model and active persona. `/greg owner guilds|data` is an owner-only data browser. The bot uses structured `slog` logging and retries transient OpenRouter and Discord errors with backoff.

## Screenshots

**Consent before reading channel history.** When the model wants earlier messages, greg asks the user first and only continues with history after *Allow history* is clicked.

![greg asks for permission before reading recent channel history, with Allow history and Continue without history buttons](docs/screenshots/history-consent.png)

**Slash commands.** The `/greg` subcommands, and the `/greg info` reply that only the caller can see.

![The /greg slash-command list with descriptions, above an ephemeral /greg info reply showing version, uptime, model and active persona](docs/screenshots/slash-commands.png)

<sub>All screenshots in this README are rendered mockups, not live captures. Their text comes from greg's actual reply strings and slash-command definitions. The users, server and channels are fictional.</sub>

## Architecture

```mermaid
flowchart LR
    D[Discord message<br/>mentioning @greg] --> C[Context building<br/>reply chain · images · emojis]
    C --> R[RAG / memory<br/>SQLite: memories + PDF chunks<br/>cosine similarity, top-K]
    R --> P[Persona resolution<br/>system prompt + model]
    P --> O[OpenRouter<br/>chat completions]
    O -->|tool call| T[Tools<br/>create_discord_poll<br/>get_recent_channel_history*]
    T -->|tool result| O
    O --> A[Reply in thread]
    A --> M[Memory classifier<br/>store durable facts]
    M --> R
    E[OpenRouter embeddings] <--> R
```

<sub>* only after the user gives consent via a button</sub>

| Package | Responsibility |
|---|---|
| `cmd/greg` | Entry point: loads config, wires everything together, shuts down gracefully |
| `internal/bot` | Discord event handling, context building, slash commands, modals, tool loop |
| `internal/rag` | SQLite schema and migrations, memories, personas, PDF ingestion, chunking, embedding retrieval |
| `internal/openrouter` | HTTP client for chat (with tools and multimodal parts) and embeddings, retry logic |
| `internal/config` | Environment-based configuration with validation and defaults |

## Tech stack

Go 1.26 · [discordgo](https://github.com/bwmarrin/discordgo) · OpenRouter (chat, tool calling, embeddings, web plugin) · SQLite ([go-sqlite3](https://github.com/mattn/go-sqlite3)) · [ledongthuc/pdf](https://github.com/ledongthuc/pdf) · Docker · Fly.io · GitHub Actions

## Getting started

Prerequisites: Go 1.26+, a C compiler (go-sqlite3 needs CGO), a Discord application with the **Message Content Intent** turned on, and an OpenRouter API key.

```bash
git clone https://github.com/Vngdv/greg.git
cd greg
cp .env.example .env        # fill in your own values
set -a && source .env && set +a
export SQLITE_PATH=./data/greg.db
go test ./...
go run ./cmd/greg
```

Slash commands are registered globally on startup. Discord can take a while to show them the first time.

## Configuration

| Variable | Required | Default | Description |
|---|---|---|---|
| `DISCORD_BOT_TOKEN` | ✅ | – | Discord bot token |
| `OPENROUTER_API_KEY` | ✅ | – | OpenRouter API key |
| `OPENROUTER_MODEL` | ✅ | – | Chat model, e.g. `x-ai/grok-4.1` |
| `OPENROUTER_EMBEDDING_MODEL` | ✅ | – | Embedding model, e.g. `openai/text-embedding-3-small` |
| `GREG_SYSTEM_PROMPT` | ✅ | – | Default system prompt (used when no persona is active) |
| `BOT_OWNER_DISCORD_ID` | – | *(empty)* | Your Discord user ID. Turns on the owner-only commands. If unset, they stay disabled |
| `OPENROUTER_BASE_URL` | – | `https://openrouter.ai/api/v1` | API base URL |
| `OPENROUTER_ENABLE_WEB_SEARCH` | – | on for `x-ai/grok-*`, otherwise off | Force web search on or off |
| `OPENROUTER_WEB_SEARCH_ENGINE` | – | `native` | Web plugin engine |
| `SQLITE_PATH` | – | `./data/greg.db` | SQLite database file |
| `RAG_TOP_K` | – | `6` | Number of retrieved items added to the prompt |
| `RAG_CHUNK_SIZE_CHARS` | – | `1200` | PDF chunk size in characters |
| `RAG_CHUNK_OVERLAP_CHARS` | – | `200` | Overlap between chunks |
| `PDF_MAX_BYTES` | – | `20971520` | Maximum PDF size (20 MiB) |
| `LOG_LEVEL` | – | `info` | `debug`, `info`, `warn`, `error` |
| `VERSION` | – | `dev` | Version shown in `/greg info` (set from the commit SHA in CI) |

## Tests

```bash
go test ./...
```

Unit tests cover configuration parsing, the OpenRouter client (against `httptest` servers, including retries and tool calls), RAG storage and retrieval, and the bot's context, command and tool handling.

## Deployment

**Docker**

```bash
docker build -t greg .
docker run --rm --env-file .env -v "$PWD/data:/data" -e SQLITE_PATH=/data/greg.db greg
```

**Fly.io** (`fly.toml`: region `fra`, volume `greg_data` mounted at `/data`)

```bash
fly launch --no-deploy                       # adjust `app` in fly.toml if needed
fly volumes create greg_data --region fra --size 3
fly secrets set DISCORD_BOT_TOKEN=... OPENROUTER_API_KEY=... \
  OPENROUTER_MODEL=... OPENROUTER_EMBEDDING_MODEL=... GREG_SYSTEM_PROMPT='You are greg.'
fly deploy
```

**GitHub Actions** (`.github/workflows/ci-cd.yml`): pull requests run `go test` and `docker build`. Pushes to `main` (and manual runs) also deploy to Fly.io. Repository secrets/variables: `FLY_API_TOKEN`, `DISCORD_BOT_TOKEN`, `OPENROUTER_API_KEY`, `OPENROUTER_MODEL`, `OPENROUTER_EMBEDDING_MODEL`, `GREG_SYSTEM_PROMPT`.

## Project status

Actively used hobby project (development March–April 2026). Possible next steps: a real vector index instead of a brute-force cosine scan, retrieval evaluation, and more tools.

## License

[MIT](LICENSE) © André (Vngdv)
