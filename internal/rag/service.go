package rag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
	_ "github.com/mattn/go-sqlite3"

	"greg/internal/config"
	"greg/internal/openrouter"
)

const maxEmbeddingBatchSize = 32

type Embedder interface {
	EmbedTexts(ctx context.Context, inputs []string) ([][]float64, error)
}

type ChatCompleter interface {
	Complete(ctx context.Context, messages []openrouter.Message) (string, error)
}

type Service struct {
	db           *sql.DB
	embedder     Embedder
	classifier   ChatCompleter
	logger       *slog.Logger
	httpClient   *http.Client
	topK         int
	chunkSize    int
	chunkOverlap int
	pdfMaxBytes  int64
}

type IngestResult struct {
	Title         string
	ChunkCount    int
	AlreadyExists bool
}

type Persona struct {
	ID        int64
	GuildID   string
	Name      string
	Prompt    string
	Model     string
	IsActive  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

type GuildDataSummary struct {
	GuildID            string
	ActivePersonaName  string
	PersonaCount       int
	MemoryCount        int
	DocumentCount      int
	DocumentChunkCount int
}

type StoredMemory struct {
	ID        int64
	Content   string
	Explicit  bool
	CreatedBy string
	MessageID string
	CreatedAt time.Time
}

type StoredDocument struct {
	ID            int64
	Title         string
	MimeType      string
	SHA256        string
	ChunkCount    int
	CreatedBy     string
	MessageID     string
	AttachmentURL string
	CreatedAt     time.Time
}

type retrievedItem struct {
	Kind       string
	Title      string
	Text       string
	Score      float64
	Explicit   bool
	DocumentID int64
}

type memoryDecision struct {
	ShouldStore bool   `json:"should_store"`
	MemoryText  string `json:"memory_text"`
	Reason      string `json:"reason"`
}

func NewService(cfg config.Config, embedder Embedder, classifier ChatCompleter, logger *slog.Logger) (*Service, error) {
	if err := os.MkdirAll(filepath.Dir(cfg.SQLitePath), 0o755); err != nil {
		return nil, fmt.Errorf("create sqlite directory: %w", err)
	}

	db, err := sql.Open("sqlite3", cfg.SQLitePath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	service := &Service{
		db:         db,
		embedder:   embedder,
		classifier: classifier,
		logger:     logger,
		httpClient: &http.Client{
			Timeout: 45 * time.Second,
		},
		topK:         cfg.RAGTopK,
		chunkSize:    cfg.RAGChunkSizeChars,
		chunkOverlap: cfg.RAGChunkOverlapChars,
		pdfMaxBytes:  cfg.PDFMaxBytes,
	}

	if err := service.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}

	return service, nil
}

func (s *Service) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Service) RetrievePrompt(ctx context.Context, guildID, query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", nil
	}

	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return "", err
	}

	queryVectors, err := s.embedder.EmbedTexts(ctx, []string{query})
	if err != nil {
		return "", fmt.Errorf("embed retrieval query: %w", err)
	}
	if len(queryVectors) == 0 {
		return "", nil
	}

	items, err := s.retrieveItems(ctx, []int64{spaceID}, queryVectors[0])
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		return "", nil
	}

	return formatRetrievedPrompt(items), nil
}

func (s *Service) ResolvePersonaPrompt(ctx context.Context, guildID, fallbackPrompt string) (string, *Persona, error) {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return fallbackPrompt, nil, err
	}

	persona, err := s.activePersonaBySpace(ctx, spaceID, guildID)
	if err != nil {
		return fallbackPrompt, nil, err
	}
	if persona == nil || strings.TrimSpace(persona.Prompt) == "" {
		return fallbackPrompt, nil, nil
	}

	return persona.Prompt, persona, nil
}

func (s *Service) ListPersonas(ctx context.Context, guildID string) ([]Persona, error) {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return nil, err
	}

	activeID, err := s.activePersonaID(ctx, spaceID)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, name, prompt, model, created_at, updated_at
		   FROM personas
		  WHERE space_id = ?
		  ORDER BY lower(name), id`,
		spaceID,
	)
	if err != nil {
		return nil, fmt.Errorf("list personas: %w", err)
	}
	defer rows.Close()

	var personas []Persona
	for rows.Next() {
		persona, err := scanPersona(rows, guildID, activeID)
		if err != nil {
			return nil, err
		}
		personas = append(personas, persona)
	}

	return personas, rows.Err()
}

func (s *Service) SavePersona(ctx context.Context, guildID, name, prompt, model string) (Persona, bool, error) {
	name = strings.TrimSpace(name)
	prompt = strings.TrimSpace(prompt)
	model = strings.TrimSpace(model)
	if name == "" {
		return Persona{}, false, errors.New("persona name is required")
	}
	if prompt == "" {
		return Persona{}, false, errors.New("persona prompt is required")
	}

	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return Persona{}, false, err
	}

	normalized := normalizePersonaName(name)

	existing, err := s.personaByNormalizedName(ctx, spaceID, guildID, normalized)
	if err != nil {
		return Persona{}, false, err
	}

	if existing != nil {
		_, err := s.db.ExecContext(
			ctx,
			`UPDATE personas
			    SET name = ?, prompt = ?, model = ?, updated_at = CURRENT_TIMESTAMP
			  WHERE id = ?`,
			name,
			prompt,
			model,
			existing.ID,
		)
		if err != nil {
			return Persona{}, false, fmt.Errorf("update persona: %w", err)
		}
		persona, err := s.personaByID(ctx, spaceID, guildID, existing.ID)
		if err != nil {
			return Persona{}, false, err
		}
		return *persona, false, nil
	}

	result, err := s.db.ExecContext(
		ctx,
		`INSERT INTO personas (space_id, name, normalized_name, prompt, model, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		spaceID,
		name,
		normalized,
		prompt,
		model,
	)
	if err != nil {
		return Persona{}, false, fmt.Errorf("insert persona: %w", err)
	}

	personaID, err := result.LastInsertId()
	if err != nil {
		return Persona{}, false, fmt.Errorf("persona last insert id: %w", err)
	}

	persona, err := s.personaByID(ctx, spaceID, guildID, personaID)
	if err != nil {
		return Persona{}, false, err
	}

	return *persona, true, nil
}

func (s *Service) UpdatePersonaPrompt(ctx context.Context, guildID string, personaID int64, prompt, model string) (Persona, error) {
	prompt = strings.TrimSpace(prompt)
	model = strings.TrimSpace(model)
	if prompt == "" {
		return Persona{}, errors.New("persona prompt is required")
	}

	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return Persona{}, err
	}

	_, err = s.db.ExecContext(
		ctx,
		`UPDATE personas
		    SET prompt = ?, model = ?, updated_at = CURRENT_TIMESTAMP
		  WHERE space_id = ? AND id = ?`,
		prompt,
		model,
		spaceID,
		personaID,
	)
	if err != nil {
		return Persona{}, fmt.Errorf("update persona prompt: %w", err)
	}

	persona, err := s.personaByID(ctx, spaceID, guildID, personaID)
	if err != nil {
		return Persona{}, err
	}
	if persona == nil {
		return Persona{}, sql.ErrNoRows
	}
	return *persona, nil
}

func (s *Service) SetActivePersona(ctx context.Context, guildID, name string) (Persona, error) {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return Persona{}, err
	}

	persona, err := s.personaByNormalizedName(ctx, spaceID, guildID, normalizePersonaName(name))
	if err != nil {
		return Persona{}, err
	}
	if persona == nil {
		return Persona{}, sql.ErrNoRows
	}

	if err := s.upsertGuildSettings(ctx, spaceID, persona.ID); err != nil {
		return Persona{}, err
	}

	persona.IsActive = true
	return *persona, nil
}

func (s *Service) ResetActivePersona(ctx context.Context, guildID string) error {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return err
	}

	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO guild_settings (space_id, active_persona_id, updated_at)
		 VALUES (?, NULL, CURRENT_TIMESTAMP)
		 ON CONFLICT(space_id) DO UPDATE SET active_persona_id = NULL, updated_at = CURRENT_TIMESTAMP`,
		spaceID,
	); err != nil {
		return fmt.Errorf("reset active persona: %w", err)
	}

	return nil
}

func (s *Service) GuildDataSummary(ctx context.Context, guildID string) (GuildDataSummary, error) {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return GuildDataSummary{}, err
	}

	summary := GuildDataSummary{GuildID: guildID}
	if err := s.db.QueryRowContext(
		ctx,
		`SELECT
			COALESCE((SELECT p.name
			            FROM guild_settings gs
			            JOIN personas p ON p.id = gs.active_persona_id
			           WHERE gs.space_id = ?), ''),
			(SELECT COUNT(*) FROM personas WHERE space_id = ?),
			(SELECT COUNT(*) FROM memories WHERE space_id = ?),
			(SELECT COUNT(*) FROM documents WHERE space_id = ?),
			(SELECT COUNT(*) FROM document_chunks WHERE space_id = ?)`,
		spaceID,
		spaceID,
		spaceID,
		spaceID,
		spaceID,
	).Scan(
		&summary.ActivePersonaName,
		&summary.PersonaCount,
		&summary.MemoryCount,
		&summary.DocumentCount,
		&summary.DocumentChunkCount,
	); err != nil {
		return GuildDataSummary{}, fmt.Errorf("guild data summary: %w", err)
	}

	return summary, nil
}

func (s *Service) ListStoredMemories(ctx context.Context, guildID string, offset, limit int) ([]StoredMemory, int, error) {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return nil, 0, err
	}

	total, err := s.countRows(ctx, `SELECT COUNT(*) FROM memories WHERE space_id = ?`, spaceID)
	if err != nil {
		return nil, 0, err
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, content, explicit, COALESCE(created_by_user_id, ''), COALESCE(source_message_id, ''), created_at
		   FROM memories
		  WHERE space_id = ?
		  ORDER BY id DESC
		  LIMIT ? OFFSET ?`,
		spaceID,
		limit,
		offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list stored memories: %w", err)
	}
	defer rows.Close()

	var memories []StoredMemory
	for rows.Next() {
		var memory StoredMemory
		var explicit int
		var createdAt string
		if err := rows.Scan(&memory.ID, &memory.Content, &explicit, &memory.CreatedBy, &memory.MessageID, &createdAt); err != nil {
			return nil, 0, fmt.Errorf("scan stored memory: %w", err)
		}
		memory.Explicit = explicit == 1
		memory.CreatedAt = parseSQLiteTime(createdAt)
		memories = append(memories, memory)
	}

	return memories, total, rows.Err()
}

func (s *Service) ListStoredDocuments(ctx context.Context, guildID string, offset, limit int) ([]StoredDocument, int, error) {
	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return nil, 0, err
	}

	total, err := s.countRows(ctx, `SELECT COUNT(*) FROM documents WHERE space_id = ?`, spaceID)
	if err != nil {
		return nil, 0, err
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT d.id, d.title, d.mime_type, d.sha256, COUNT(c.id), COALESCE(d.created_by_user_id, ''), COALESCE(d.source_message_id, ''), COALESCE(d.source_attachment_url, ''), d.created_at
		   FROM documents d
		   LEFT JOIN document_chunks c ON c.document_id = d.id
		  WHERE d.space_id = ?
		  GROUP BY d.id, d.title, d.mime_type, d.sha256, d.created_by_user_id, d.source_message_id, d.source_attachment_url, d.created_at
		  ORDER BY d.id DESC
		  LIMIT ? OFFSET ?`,
		spaceID,
		limit,
		offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list stored documents: %w", err)
	}
	defer rows.Close()

	var documents []StoredDocument
	for rows.Next() {
		var document StoredDocument
		var createdAt string
		if err := rows.Scan(
			&document.ID,
			&document.Title,
			&document.MimeType,
			&document.SHA256,
			&document.ChunkCount,
			&document.CreatedBy,
			&document.MessageID,
			&document.AttachmentURL,
			&createdAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scan stored document: %w", err)
		}
		document.CreatedAt = parseSQLiteTime(createdAt)
		documents = append(documents, document)
	}

	return documents, total, rows.Err()
}

func (s *Service) SaveExplicitMemory(ctx context.Context, guildID, userID, messageID, content string) error {
	return s.saveMemory(ctx, guildID, userID, messageID, content, true)
}

func (s *Service) saveMemory(ctx context.Context, guildID, userID, messageID, content string, explicit bool) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}

	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return err
	}

	vectors, err := s.embedder.EmbedTexts(ctx, []string{content})
	if err != nil {
		return fmt.Errorf("embed explicit memory: %w", err)
	}
	if len(vectors) == 0 {
		return errors.New("embedding service returned no vector for explicit memory")
	}

	explicitValue := 0
	if explicit {
		explicitValue = 1
	}

	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO memories (space_id, content, embedding_json, source_message_id, created_by_user_id, explicit, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
		spaceID,
		content,
		mustJSON(vectors[0]),
		messageID,
		userID,
		explicitValue,
	)
	if err != nil {
		return fmt.Errorf("insert explicit memory: %w", err)
	}

	return nil
}

func (s *Service) MaybeStoreConversationMemory(ctx context.Context, guildID, userID, messageID, userText, botReply string) error {
	userText = strings.TrimSpace(userText)
	botReply = strings.TrimSpace(botReply)
	if userText == "" || botReply == "" {
		return nil
	}

	decision, err := s.classifyMemory(ctx, userText, botReply)
	if err != nil {
		return err
	}
	if !decision.ShouldStore {
		return nil
	}

	return s.saveMemory(ctx, guildID, userID, messageID, decision.MemoryText, false)
}

func (s *Service) IngestPDF(ctx context.Context, guildID, userID, messageID, title, sourceURL string) (IngestResult, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "document.pdf"
	}

	content, err := s.downloadPDF(ctx, sourceURL)
	if err != nil {
		return IngestResult{}, err
	}

	checksum := sha256.Sum256(content)
	sha := hex.EncodeToString(checksum[:])

	spaceID, err := s.ensureGuildSpace(ctx, guildID)
	if err != nil {
		return IngestResult{}, err
	}

	exists, err := s.documentExists(ctx, spaceID, sha)
	if err != nil {
		return IngestResult{}, err
	}
	if exists {
		return IngestResult{
			Title:         title,
			AlreadyExists: true,
		}, nil
	}

	text, err := extractPDFText(content)
	if err != nil {
		return IngestResult{}, err
	}
	text = normalizeText(text)
	if text == "" {
		return IngestResult{}, errors.New("pdf text extraction returned no usable text")
	}

	chunks := chunkText(text, s.chunkSize, s.chunkOverlap)
	if len(chunks) == 0 {
		return IngestResult{}, errors.New("pdf chunking produced no chunks")
	}

	embeddings, err := s.embedInBatches(ctx, chunks)
	if err != nil {
		return IngestResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return IngestResult{}, fmt.Errorf("begin pdf transaction: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(
		ctx,
		`INSERT INTO documents (space_id, sha256, title, mime_type, source_message_id, source_attachment_url, created_by_user_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
		spaceID,
		sha,
		title,
		"application/pdf",
		messageID,
		sourceURL,
		userID,
	)
	if err != nil {
		return IngestResult{}, fmt.Errorf("insert document: %w", err)
	}

	documentID, err := result.LastInsertId()
	if err != nil {
		return IngestResult{}, fmt.Errorf("document last insert id: %w", err)
	}

	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT INTO document_chunks (document_id, space_id, chunk_index, text, embedding_json, created_at)
		 VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)`,
	)
	if err != nil {
		return IngestResult{}, fmt.Errorf("prepare chunk insert: %w", err)
	}
	defer stmt.Close()

	for i, chunk := range chunks {
		if _, err := stmt.ExecContext(ctx, documentID, spaceID, i, chunk, mustJSON(embeddings[i])); err != nil {
			return IngestResult{}, fmt.Errorf("insert chunk %d: %w", i, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return IngestResult{}, fmt.Errorf("commit pdf transaction: %w", err)
	}

	return IngestResult{
		Title:      title,
		ChunkCount: len(chunks),
	}, nil
}

func (s *Service) migrate(ctx context.Context) error {
	statements := []string{
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA foreign_keys = ON;`,
		`CREATE TABLE IF NOT EXISTS knowledge_spaces (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			scope_type TEXT NOT NULL,
			scope_key TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS space_links (
			space_id INTEGER NOT NULL,
			linked_space_id INTEGER NOT NULL,
			UNIQUE(space_id, linked_space_id)
		);`,
		`CREATE TABLE IF NOT EXISTS documents (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			space_id INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			title TEXT NOT NULL,
			mime_type TEXT NOT NULL,
			source_message_id TEXT,
			source_attachment_url TEXT,
			created_by_user_id TEXT,
			created_at DATETIME NOT NULL,
			UNIQUE(space_id, sha256)
		);`,
		`CREATE TABLE IF NOT EXISTS document_chunks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			document_id INTEGER NOT NULL,
			space_id INTEGER NOT NULL,
			chunk_index INTEGER NOT NULL,
			text TEXT NOT NULL,
			embedding_json TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS memories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			space_id INTEGER NOT NULL,
			content TEXT NOT NULL,
			embedding_json TEXT NOT NULL,
			source_message_id TEXT,
			created_by_user_id TEXT,
			explicit INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS personas (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			space_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			normalized_name TEXT NOT NULL,
			prompt TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			UNIQUE(space_id, normalized_name)
		);`,
		`CREATE TABLE IF NOT EXISTS guild_settings (
			space_id INTEGER PRIMARY KEY,
			active_persona_id INTEGER,
			updated_at DATETIME NOT NULL
		);`,
	}

	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("run sqlite migration: %w", err)
		}
	}

	if _, err := s.db.ExecContext(ctx, `ALTER TABLE personas ADD COLUMN model TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
		return fmt.Errorf("add personas.model migration: %w", err)
	}

	return nil
}

func (s *Service) ensureGuildSpace(ctx context.Context, guildID string) (int64, error) {
	if strings.TrimSpace(guildID) == "" {
		return 0, errors.New("guild id is required for knowledge space")
	}

	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO knowledge_spaces (scope_type, scope_key, name, created_at)
		 VALUES ('guild', ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(scope_key) DO NOTHING`,
		guildID,
		"Guild "+guildID,
	); err != nil {
		return 0, fmt.Errorf("ensure guild space: %w", err)
	}

	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM knowledge_spaces WHERE scope_key = ?`, guildID).Scan(&id); err != nil {
		return 0, fmt.Errorf("select guild space: %w", err)
	}

	return id, nil
}

func (s *Service) activePersonaBySpace(ctx context.Context, spaceID int64, guildID string) (*Persona, error) {
	activeID, err := s.activePersonaID(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if activeID == 0 {
		return nil, nil
	}

	return s.personaByID(ctx, spaceID, guildID, activeID)
}

func (s *Service) activePersonaID(ctx context.Context, spaceID int64) (int64, error) {
	var activeID sql.NullInt64
	err := s.db.QueryRowContext(
		ctx,
		`SELECT active_persona_id
		   FROM guild_settings
		  WHERE space_id = ?`,
		spaceID,
	).Scan(&activeID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("select active persona id: %w", err)
	}
	if !activeID.Valid {
		return 0, nil
	}
	return activeID.Int64, nil
}

func (s *Service) personaByID(ctx context.Context, spaceID int64, guildID string, personaID int64) (*Persona, error) {
	activeID, err := s.activePersonaID(ctx, spaceID)
	if err != nil {
		return nil, err
	}

	row := s.db.QueryRowContext(
		ctx,
		`SELECT id, name, prompt, model, created_at, updated_at
		   FROM personas
		  WHERE space_id = ? AND id = ?`,
		spaceID,
		personaID,
	)

	persona, err := scanPersona(row, guildID, activeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &persona, nil
}

func (s *Service) personaByNormalizedName(ctx context.Context, spaceID int64, guildID, normalized string) (*Persona, error) {
	activeID, err := s.activePersonaID(ctx, spaceID)
	if err != nil {
		return nil, err
	}

	row := s.db.QueryRowContext(
		ctx,
		`SELECT id, name, prompt, model, created_at, updated_at
		   FROM personas
		  WHERE space_id = ? AND normalized_name = ?`,
		spaceID,
		normalized,
	)

	persona, err := scanPersona(row, guildID, activeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &persona, nil
}

func (s *Service) upsertGuildSettings(ctx context.Context, spaceID, activePersonaID int64) error {
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO guild_settings (space_id, active_persona_id, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(space_id) DO UPDATE SET active_persona_id = excluded.active_persona_id, updated_at = CURRENT_TIMESTAMP`,
		spaceID,
		activePersonaID,
	)
	if err != nil {
		return fmt.Errorf("upsert guild settings: %w", err)
	}
	return nil
}

func (s *Service) countRows(ctx context.Context, query string, args ...any) (int, error) {
	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count rows: %w", err)
	}
	return total, nil
}

func (s *Service) documentExists(ctx context.Context, spaceID int64, sha string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM documents WHERE space_id = ? AND sha256 = ?)`,
		spaceID,
		sha,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check document exists: %w", err)
	}
	return exists == 1, nil
}

func (s *Service) embedInBatches(ctx context.Context, texts []string) ([][]float64, error) {
	var embeddings [][]float64
	for start := 0; start < len(texts); start += maxEmbeddingBatchSize {
		end := start + maxEmbeddingBatchSize
		if end > len(texts) {
			end = len(texts)
		}
		batchEmbeddings, err := s.embedder.EmbedTexts(ctx, texts[start:end])
		if err != nil {
			return nil, fmt.Errorf("embed batch: %w", err)
		}
		embeddings = append(embeddings, batchEmbeddings...)
	}
	return embeddings, nil
}

func (s *Service) retrieveItems(ctx context.Context, spaceIDs []int64, queryEmbedding []float64) ([]retrievedItem, error) {
	var items []retrievedItem

	documentRows, err := s.queryDocumentChunks(ctx, spaceIDs)
	if err != nil {
		return nil, err
	}

	memoryRows, err := s.queryMemories(ctx, spaceIDs)
	if err != nil {
		return nil, err
	}

	items = append(items, scoreDocumentRows(queryEmbedding, documentRows)...)
	items = append(items, scoreMemoryRows(queryEmbedding, memoryRows)...)
	if len(items) == 0 {
		return nil, nil
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].Score > items[j].Score
	})

	if len(items) > s.topK {
		items = items[:s.topK]
	}

	return items, nil
}

type documentRow struct {
	Title         string
	Text          string
	EmbeddingJSON string
}

type memoryRow struct {
	Text          string
	EmbeddingJSON string
	Explicit      bool
}

type scanner interface {
	Scan(dest ...any) error
}

func (s *Service) queryDocumentChunks(ctx context.Context, spaceIDs []int64) ([]documentRow, error) {
	if len(spaceIDs) == 0 {
		return nil, nil
	}

	query, args := buildInQuery(
		`SELECT d.title, c.text, c.embedding_json
		   FROM document_chunks c
		   JOIN documents d ON d.id = c.document_id
		  WHERE c.space_id IN (%s)`,
		spaceIDs,
	)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query document chunks: %w", err)
	}
	defer rows.Close()

	var results []documentRow
	for rows.Next() {
		var row documentRow
		if err := rows.Scan(&row.Title, &row.Text, &row.EmbeddingJSON); err != nil {
			return nil, fmt.Errorf("scan document chunk: %w", err)
		}
		results = append(results, row)
	}

	return results, rows.Err()
}

func (s *Service) queryMemories(ctx context.Context, spaceIDs []int64) ([]memoryRow, error) {
	if len(spaceIDs) == 0 {
		return nil, nil
	}

	query, args := buildInQuery(
		`SELECT content, embedding_json, explicit
		   FROM memories
		  WHERE space_id IN (%s)`,
		spaceIDs,
	)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query memories: %w", err)
	}
	defer rows.Close()

	var results []memoryRow
	for rows.Next() {
		var row memoryRow
		var explicit int
		if err := rows.Scan(&row.Text, &row.EmbeddingJSON, &explicit); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		row.Explicit = explicit == 1
		results = append(results, row)
	}

	return results, rows.Err()
}

func scoreDocumentRows(queryEmbedding []float64, rows []documentRow) []retrievedItem {
	items := make([]retrievedItem, 0, len(rows))
	for _, row := range rows {
		vector, err := parseVector(row.EmbeddingJSON)
		if err != nil {
			continue
		}
		items = append(items, retrievedItem{
			Kind:  "document",
			Title: row.Title,
			Text:  row.Text,
			Score: cosineSimilarity(queryEmbedding, vector),
		})
	}
	return items
}

func scoreMemoryRows(queryEmbedding []float64, rows []memoryRow) []retrievedItem {
	items := make([]retrievedItem, 0, len(rows))
	for _, row := range rows {
		vector, err := parseVector(row.EmbeddingJSON)
		if err != nil {
			continue
		}
		items = append(items, retrievedItem{
			Kind:     "memory",
			Text:     row.Text,
			Score:    cosineSimilarity(queryEmbedding, vector),
			Explicit: row.Explicit,
		})
	}
	return items
}

func formatRetrievedPrompt(items []retrievedItem) string {
	if len(items) == 0 {
		return ""
	}

	var builder strings.Builder
	builder.WriteString("Relevant long-term memory and indexed knowledge for this server:\n")
	for _, item := range items {
		switch item.Kind {
		case "memory":
			prefix := "MEMORY"
			if item.Explicit {
				prefix = "EXPLICIT_MEMORY"
			}
			builder.WriteString("- [")
			builder.WriteString(prefix)
			builder.WriteString("] ")
			builder.WriteString(item.Text)
			builder.WriteByte('\n')
		case "document":
			builder.WriteString("- [DOCUMENT ")
			builder.WriteString(item.Title)
			builder.WriteString("] ")
			builder.WriteString(item.Text)
			builder.WriteByte('\n')
		}
	}
	builder.WriteString("Use this only when relevant, and do not claim memory or document facts that are not shown above.")
	return strings.TrimSpace(builder.String())
}

func (s *Service) classifyMemory(ctx context.Context, userText, botReply string) (memoryDecision, error) {
	if s.classifier == nil {
		return memoryDecision{}, nil
	}

	response, err := s.classifier.Complete(ctx, []openrouter.Message{
		openrouter.TextMessage("system", "You extract durable long-term memory from a Discord conversation. Return strict JSON with keys should_store, memory_text, reason. Store only stable user preferences, personal facts, recurring constraints, or commitments that will matter later. Ignore transient requests, greetings, and one-off chatter."),
		openrouter.TextMessage("user", "User message:\n"+userText+"\n\nBot reply:\n"+botReply),
	})
	if err != nil {
		return memoryDecision{}, fmt.Errorf("classify memory: %w", err)
	}

	decision, err := parseMemoryDecision(response)
	if err != nil {
		return memoryDecision{}, fmt.Errorf("parse memory decision: %w", err)
	}

	return decision, nil
}

func parseMemoryDecision(raw string) (memoryDecision, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)

	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start == -1 || end == -1 || end < start {
		return memoryDecision{}, errors.New("no json object found in memory classifier response")
	}

	raw = raw[start : end+1]

	var decision memoryDecision
	if err := json.Unmarshal([]byte(raw), &decision); err != nil {
		return memoryDecision{}, err
	}

	decision.MemoryText = strings.TrimSpace(decision.MemoryText)
	if decision.ShouldStore && decision.MemoryText == "" {
		return memoryDecision{}, errors.New("classifier said to store memory but returned empty text")
	}

	return decision, nil
}

func (s *Service) downloadPDF(ctx context.Context, sourceURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create pdf request: %w", err)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download pdf: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("download pdf returned %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, s.pdfMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read pdf body: %w", err)
	}
	if int64(len(body)) > s.pdfMaxBytes {
		return nil, fmt.Errorf("pdf exceeds max size of %d bytes", s.pdfMaxBytes)
	}

	return body, nil
}

func extractPDFText(content []byte) (string, error) {
	tempFile, err := os.CreateTemp("", "greg-*.pdf")
	if err != nil {
		return "", fmt.Errorf("create temp pdf file: %w", err)
	}
	defer os.Remove(tempFile.Name())
	defer tempFile.Close()

	if _, err := tempFile.Write(content); err != nil {
		return "", fmt.Errorf("write temp pdf file: %w", err)
	}

	file, reader, err := pdf.Open(tempFile.Name())
	if err != nil {
		return "", fmt.Errorf("open pdf: %w", err)
	}
	defer file.Close()

	textReader, err := reader.GetPlainText()
	if err != nil {
		return "", fmt.Errorf("extract plain text from pdf: %w", err)
	}

	var buffer bytes.Buffer
	if _, err := buffer.ReadFrom(textReader); err != nil {
		return "", fmt.Errorf("read extracted pdf text: %w", err)
	}

	return buffer.String(), nil
}

func normalizeText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var normalized []string
	lastBlank := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if !lastBlank {
				normalized = append(normalized, "")
			}
			lastBlank = true
			continue
		}

		normalized = append(normalized, strings.Join(strings.Fields(line), " "))
		lastBlank = false
	}

	return strings.TrimSpace(strings.Join(normalized, "\n"))
}

func chunkText(text string, size, overlap int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if size <= 0 {
		return []string{text}
	}
	if overlap < 0 {
		overlap = 0
	}
	if overlap >= size {
		overlap = size / 4
	}

	runes := []rune(text)
	if len(runes) <= size {
		return []string{text}
	}

	step := size - overlap
	if step <= 0 {
		step = size
	}

	var chunks []string
	for start := 0; start < len(runes); start += step {
		end := start + size
		if end > len(runes) {
			end = len(runes)
		}
		chunk := strings.TrimSpace(string(runes[start:end]))
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
		if end == len(runes) {
			break
		}
	}

	return chunks
}

func cosineSimilarity(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}

	var dotProduct float64
	var magnitudeA float64
	var magnitudeB float64

	for i := range a {
		dotProduct += a[i] * b[i]
		magnitudeA += a[i] * a[i]
		magnitudeB += b[i] * b[i]
	}

	if magnitudeA == 0 || magnitudeB == 0 {
		return 0
	}

	return dotProduct / (math.Sqrt(magnitudeA) * math.Sqrt(magnitudeB))
}

func mustJSON(vector []float64) string {
	data, err := json.Marshal(vector)
	if err != nil {
		return "[]"
	}
	return string(data)
}

func parseVector(raw string) ([]float64, error) {
	var vector []float64
	if err := json.Unmarshal([]byte(raw), &vector); err != nil {
		return nil, err
	}
	return vector, nil
}

func buildInQuery(base string, ids []int64) (string, []any) {
	placeholders := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	return fmt.Sprintf(base, strings.Join(placeholders, ",")), args
}

func scanPersona(row scanner, guildID string, activeID int64) (Persona, error) {
	var persona Persona
	var createdAt string
	var updatedAt string
	if err := row.Scan(&persona.ID, &persona.Name, &persona.Prompt, &persona.Model, &createdAt, &updatedAt); err != nil {
		return Persona{}, err
	}
	persona.GuildID = guildID
	persona.IsActive = persona.ID == activeID
	persona.CreatedAt = parseSQLiteTime(createdAt)
	persona.UpdatedAt = parseSQLiteTime(updatedAt)
	return persona, nil
}

func normalizePersonaName(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(name)), " "))
}

func parseSQLiteTime(raw string) time.Time {
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}
