# greg

`greg` is a Discord bot written in Go. It only responds when it is explicitly mentioned in a guild channel, either by direct bot mention or by mentioning the bot's own managed role, and it sends OpenRouter the mention message plus the replied-to message as context when one exists.

## Behavior

- Ignores DMs.
- Ignores messages from bots.
- Ignores messages that do not explicitly mention the bot user or the bot's own managed role.
- Includes the full mention message, including `@greg`, in the OpenRouter request.
- Includes image attachments and embed images in the OpenRouter context when present.
- Walks the full reply chain and includes all earlier messages in order when the mention is posted in a reply thread.
- Exposes the current server's custom emojis to the model so replies can use valid emoji tokens from that guild.
- Supports long-term per-server memory and PDF-backed RAG using a local SQLite database on disk.
- Supports `remember` for explicit long-term memory and `index this pdf` for PDF ingestion directly from Discord.
- Enables OpenRouter web search automatically for `x-ai/grok-*` models unless you explicitly disable it.
- Replies in-thread to the triggering Discord message.
- Registers ephemeral slash commands for bot info, per-server persona management, and an owner-only data browser.
- Uses Discord modals to create and edit personas, with the default or current system prompt prefilled.

## Environment

Required variables:

- `DISCORD_BOT_TOKEN`
- `OPENROUTER_API_KEY`
- `OPENROUTER_MODEL`
- `OPENROUTER_EMBEDDING_MODEL`
- `GREG_SYSTEM_PROMPT`

Optional variables:

- `VERSION` to override the bot version shown in `/greg info`; defaults to `dev`
- `BOT_OWNER_DISCORD_ID` to override the owner-only command access; defaults to `138701123564339201`
- `LOG_LEVEL` with `debug`, `info`, `warn`, or `error`
- `OPENROUTER_BASE_URL` if you need to override the API base URL
- `OPENROUTER_ENABLE_WEB_SEARCH` to force web search on or off
- `OPENROUTER_WEB_SEARCH_ENGINE` to override the OpenRouter web plugin engine; defaults to `native`
- `SQLITE_PATH` to control where the local SQLite database is stored
- `RAG_TOP_K` to control how many retrieved items are injected
- `RAG_CHUNK_SIZE_CHARS` and `RAG_CHUNK_OVERLAP_CHARS` to control PDF chunking
- `PDF_MAX_BYTES` to cap uploaded PDF size

## Local Run

1. Create a real env file or export the variables from `.env.example`.
2. Run `go mod tidy`.
3. Run `go test ./...`.
4. Run `go run ./cmd/greg`.

Make sure the Discord bot has the `MESSAGE CONTENT INTENT` enabled in the Discord developer portal.
Slash commands are registered globally on startup, so Discord may take a short time to refresh the command list after the bot first comes online.

## Docker

Build:

```bash
docker build -t greg .
```

Run:

```bash
docker run --rm --env-file .env greg
```

## Fly.io

1. Create the Fly app if needed: `fly launch --no-deploy`.
2. Set secrets:

```bash
fly secrets set \
  DISCORD_BOT_TOKEN=... \
  OPENROUTER_API_KEY=... \
  OPENROUTER_MODEL=... \
  OPENROUTER_EMBEDDING_MODEL=... \
  GREG_SYSTEM_PROMPT='You are greg.'
```

3. Create the volume once: `fly volumes create greg_data --region fra --size 3`
4. Adjust `app` in `fly.toml` if `greg` is not available.
5. Deploy with `fly deploy`.

## GitHub Actions

The repository includes `.github/workflows/ci-cd.yml`.

- Pull requests run `go test ./...` and `docker build`.
- Pushes to `main` run tests, build the Docker image, and deploy to Fly.io.
- Manual deploys are available through `workflow_dispatch`.

Required GitHub secret:

- `FLY_API_TOKEN`
- `DISCORD_BOT_TOKEN`
- `OPENROUTER_API_KEY`
- `OPENROUTER_MODEL` as a GitHub Variable or Secret
- `OPENROUTER_EMBEDDING_MODEL` as a GitHub Variable or Secret
- `GREG_SYSTEM_PROMPT` as a GitHub Variable or Secret
- `VERSION` is injected automatically from `github.sha` during deploy

Recommended repository setup:

- keep your Fly app name correct in `fly.toml`
- protect the `main` branch so deployments only happen from reviewed changes
