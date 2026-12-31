// SPDX-License-Identifier: Apache-2.0

// Package studio implements the NOCA Studio backend: multi-VM Looking Glass &
// QEMU screen streaming, QMP input control, multimodal Computer-Use agent loops,
// OpenCode IDE integration, multi-VM AI swarm orchestration, MCP tool server,
// and SQLite session persistence.
package studio

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/router"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// ModelProfile describes a configured LLM / Computer-Use endpoint.
type ModelProfile struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ProviderType string `json:"provider_type"` // openai | anthropic | opencode | noca-router
	BaseURL      string `json:"base_url"`
	Model        string `json:"model"`
	APIKeyEnv    string `json:"api_key_env,omitempty"`
	APIKey       string `json:"api_key,omitempty"`
	Vision       bool   `json:"vision"`
	Tools        bool   `json:"tools"`
	Source       string `json:"source"` // custom | noca-router | opencode | env
	IsDefault    bool   `json:"is_default"`
}

// Session represents one persisted IDE prompt / computer-use / opencode thread.
type Session struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Mode      string   `json:"mode"` // computer-use | opencode | swarm | noca
	Targets   []string `json:"targets"`
	ModelID   string   `json:"model_id"`
	CreatedAt int64    `json:"created_at"`
	UpdatedAt int64    `json:"updated_at"`
}

// ToolCallRecord stores one agent tool invocation and its outcome.
type ToolCallRecord struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Args       map[string]any `json:"args,omitempty"`
	Result     string         `json:"result,omitempty"`
	Error      string         `json:"error,omitempty"`
	Status     string         `json:"status"` // pending | approved | denied | running | ok | error
	VM         string         `json:"vm,omitempty"`
	ImageData  string         `json:"image_data,omitempty"` // optional data:image/jpeg;base64,...
	DurationMS int64          `json:"duration_ms,omitempty"`
}

// Message is one entry in a Session timeline.
type Message struct {
	ID        string           `json:"id"`
	SessionID string           `json:"session_id"`
	Role      string           `json:"role"` // user | assistant | system | tool | inject
	Content   string           `json:"content"`
	Thinking  string           `json:"thinking,omitempty"`
	ToolCalls []ToolCallRecord `json:"tool_calls,omitempty"`
	Images    []string         `json:"images,omitempty"`
	Meta      map[string]any   `json:"meta,omitempty"`
	CreatedAt int64            `json:"created_at"`
}

// SwarmWorker tracks one VM worker inside a Multi-VM SwarmRun.
type SwarmWorker struct {
	ID            string           `json:"id"`
	VM            string           `json:"vm"`
	Template      string           `json:"template,omitempty"`
	Disposable    bool             `json:"disposable,omitempty"`
	Subtask       string           `json:"subtask"`
	Status        string           `json:"status"` // queued | spawning | running | paused | completed | failed | cancelled
	Steps         int              `json:"steps"`
	LastAction    string           `json:"last_action,omitempty"`
	LastError     string           `json:"last_error,omitempty"`
	Output        string           `json:"output,omitempty"`
	SessionID     string           `json:"session_id,omitempty"`
	ToolCalls     []ToolCallRecord `json:"tool_calls,omitempty"`
	StartedAt     int64            `json:"started_at,omitempty"`
	CompletedAt   int64            `json:"completed_at,omitempty"`
	LastFrameTime int64            `json:"last_frame_time,omitempty"`
}

// SwarmRun represents a multi-VM AI agent swarm execution.
type SwarmRun struct {
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Goal      string        `json:"goal"`
	Strategy  string        `json:"strategy"` // parallel | coordinator | pipeline
	Mode      string        `json:"mode"`     // computer-use | opencode
	ModelID   string        `json:"model_id"`
	Status    string        `json:"status"` // planning | running | synthesizing | completed | failed | cancelled
	Plan      string        `json:"plan,omitempty"`
	Summary   string        `json:"summary,omitempty"`
	Error     string        `json:"error,omitempty"`
	Workers   []SwarmWorker `json:"workers"`
	CreatedAt int64         `json:"created_at"`
	UpdatedAt int64         `json:"updated_at"`
}

// Store persists sessions, messages, swarm runs, and model profiles in SQLite.
type Store struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

// DefaultStorePath returns ~/.local/share/noca-studio/studio.db.
func DefaultStorePath() string {
	if env := strings.TrimSpace(os.Getenv("NOCA_STUDIO_DB")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "noca-studio.db")
	}
	return filepath.Join(home, ".local", "share", "noca-studio", "studio.db")
}

// OpenStore opens or creates the SQLite store and runs schema migrations.
func OpenStore(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultStorePath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create studio data dir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open studio sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.seedDiscoveredModels()
	return s, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	mode TEXT NOT NULL,
	targets_json TEXT NOT NULL DEFAULT '[]',
	model_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	thinking TEXT NOT NULL DEFAULT '',
	tool_calls_json TEXT NOT NULL DEFAULT '[]',
	images_json TEXT NOT NULL DEFAULT '[]',
	meta_json TEXT NOT NULL DEFAULT '{}',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, created_at);
CREATE TABLE IF NOT EXISTS swarms (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	goal TEXT NOT NULL,
	strategy TEXT NOT NULL,
	mode TEXT NOT NULL,
	model_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	plan TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	workers_json TEXT NOT NULL DEFAULT '[]',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS models (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	provider_type TEXT NOT NULL,
	base_url TEXT NOT NULL,
	model TEXT NOT NULL,
	api_key_env TEXT NOT NULL DEFAULT '',
	api_key TEXT NOT NULL DEFAULT '',
	vision INTEGER NOT NULL DEFAULT 1,
	tools INTEGER NOT NULL DEFAULT 1,
	source TEXT NOT NULL DEFAULT 'custom',
	is_default INTEGER NOT NULL DEFAULT 0
);
`
	_, err := s.db.Exec(schema)
	return err
}

func (s *Store) seedDiscoveredModels() {
	existing, _ := s.ListModels()
	byID := make(map[string]ModelProfile, len(existing))
	var currentDefault *ModelProfile
	for i := range existing {
		byID[existing[i].ID] = existing[i]
		if existing[i].IsDefault {
			currentDefault = &existing[i]
		}
	}
	preferredDefault := s.upsertDiscoveredModels(DiscoverModelProfiles(), byID, currentDefault == nil)
	s.repairStaleDefaultModel(currentDefault, preferredDefault)
}

func (s *Store) upsertDiscoveredModels(discovered []ModelProfile, byID map[string]ModelProfile, needDefault bool) string {
	var preferredDefault string
	for _, m := range discovered {
		if m.IsDefault {
			preferredDefault = m.ID
		}
		if prev, ok := byID[m.ID]; ok {
			if prev.Source == "opencode" && prev.Model != m.Model {
				prev.Model = m.Model
				_ = s.SaveModel(prev)
			}
			continue
		}
		m.IsDefault = needDefault && m.IsDefault
		_ = s.SaveModel(m)
	}
	return preferredDefault
}

func (s *Store) repairStaleDefaultModel(currentDefault *ModelProfile, preferredDefault string) {
	if preferredDefault == "" || currentDefault == nil || !strings.HasPrefix(currentDefault.ID, "noca-router:") {
		return
	}
	if routerUp, _ := checkNOCARouterHealth(); routerUp {
		return
	}
	if live, err := s.ResolveModel(preferredDefault); err == nil && live.ID == preferredDefault {
		live.IsDefault = true
		_ = s.SaveModel(live)
	}
}

// DiscoverModelProfiles inspects OpenCode auth, ~/.noca/router.yaml,
// ~/.config/opencode/opencode.jsonc, and standard environment variables without
// exposing secret values.
func DiscoverModelProfiles() []ModelProfile {
	var out []ModelProfile
	seen := map[string]bool{}
	add := func(m ModelProfile) {
		if m.ID == "" || seen[m.ID] {
			return
		}
		seen[m.ID] = true
		out = append(out, m)
	}

	routerUp, _ := checkNOCARouterHealth()
	if routerUp {
		discoverFromNOCARouter(add)
	}
	discoverFromOpenCodeAuth(add)
	discoverFromOpenCodeConfig(add)
	if !routerUp {
		discoverFromNOCARouter(add)
	}
	discoverFromEnv(add)

	if len(out) > 0 {
		out[0].IsDefault = true
	}
	return out
}

func discoverFromOpenCodeAuth(add func(ModelProfile)) {
	if readOpenCodeAuthKey("openrouter") == "" && os.Getenv("OPENROUTER_API_KEY") == "" {
		return
	}
	presets := []struct {
		id    string
		name  string
		model string
	}{
		{"openrouter:deepseek-v4.1-flash", "DeepSeek V4.1 Flash (OpenRouter · Fast Vision+Tools)", "deepseek/deepseek-v4.1-flash-1214"},
		{"openrouter:gemini-4-neon", "Gemini 4 Neon (OpenRouter · Vision+Reasoning)", "google/gemini-4-neon"},
		{"openrouter:claude-sonnet-4.5", "Claude Sonnet 4.5 (OpenRouter · Computer-Use)", "anthropic/claude-sonnet-4.5"},
		{"openrouter:gpt-4o", "GPT-4o (OpenRouter · Vision+Tools)", "openai/gpt-4o"},
	}
	for _, p := range presets {
		add(ModelProfile{
			ID:           p.id,
			Name:         p.name,
			ProviderType: "openai",
			BaseURL:      "https://openrouter.ai/api/v1",
			Model:        p.model,
			APIKeyEnv:    "OPENROUTER_API_KEY",
			Vision:       true,
			Tools:        true,
			Source:       "opencode-auth",
		})
	}
}

func discoverFromNOCARouter(add func(ModelProfile)) {
	cfg, err := router.LoadConfig(config.RouterConfigPath())
	if err != nil {
		return
	}
	listenURL := "http://" + strings.TrimPrefix(cfg.Listen, "http://") + "/v1"
	for alias, rt := range cfg.Routes {
		add(ModelProfile{
			ID:           "noca-router:" + alias,
			Name:         fmt.Sprintf("NOCA Router: %s (%s)", alias, rt.Model),
			ProviderType: "openai",
			BaseURL:      listenURL,
			Model:        alias,
			Vision:       true,
			Tools:        true,
			Source:       "noca-router",
		})
		if prov, ok := cfg.Providers[rt.Provider]; ok && prov.BaseURL != "" {
			base := strings.TrimRight(prov.BaseURL, "/")
			if !strings.HasSuffix(base, "/v1") {
				base += "/v1"
			}
			add(ModelProfile{
				ID:           "noca-direct:" + rt.Provider + ":" + rt.Model,
				Name:         fmt.Sprintf("%s / %s", rt.Provider, rt.Model),
				ProviderType: "openai",
				BaseURL:      base,
				Model:        rt.Model,
				APIKeyEnv:    prov.APIKeyEnv,
				Vision:       true,
				Tools:        true,
				Source:       "noca-router",
			})
		}
	}
}

var (
	jsoncLineCommentRE  = regexp.MustCompile(`(?m)^\s*//.*$`)
	jsoncTrailingCommRE = regexp.MustCompile(`,(\s*[}\]])`)
)

func discoverFromOpenCodeConfig(add func(ModelProfile)) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	for _, rel := range []string{".config/opencode/opencode.jsonc", ".config/opencode/opencode.json"} {
		raw, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil {
			continue
		}
		parseOpenCodeProviders(raw, add)
		break
	}
}

func parseOpenCodeProviders(raw []byte, add func(ModelProfile)) {
	cleaned := jsoncLineCommentRE.ReplaceAllString(string(raw), "")
	cleaned = jsoncTrailingCommRE.ReplaceAllString(cleaned, "$1")
	var doc struct {
		Provider map[string]struct {
			Name    string `json:"name"`
			Options struct {
				BaseURL string `json:"baseURL"`
			} `json:"options"`
			Models map[string]struct {
				Name string `json:"name"`
			} `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(cleaned), &doc); err != nil {
		return
	}
	for pname, prov := range doc.Provider {
		base, keyEnv := resolveProviderDefaults(pname, prov.Options.BaseURL)
		for mid, m := range prov.Models {
			normModel := normalizeModelForEndpoint(base, mid)
			label := m.Name
			if label == "" {
				label = normModel
			}
			add(ModelProfile{
				ID:           "opencode:" + pname + ":" + normModel,
				Name:         fmt.Sprintf("%s (%s)", label, pname),
				ProviderType: "openai",
				BaseURL:      base,
				Model:        normModel,
				APIKeyEnv:    keyEnv,
				Vision:       true,
				Tools:        true,
				Source:       "opencode",
			})
		}
	}
}

func resolveProviderDefaults(providerName, baseURL string) (string, string) {
	if baseURL != "" {
		return strings.TrimRight(baseURL, "/"), ""
	}
	switch strings.ToLower(providerName) {
	case "openrouter":
		return "https://openrouter.ai/api/v1", "OPENROUTER_API_KEY"
	case "openai":
		return "https://api.openai.com/v1", "OPENAI_API_KEY"
	case "anthropic":
		return "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY"
	default:
		return "http://127.0.0.1:8090/v1", ""
	}
}

func discoverFromEnv(add func(ModelProfile)) {
	if os.Getenv("OPENROUTER_API_KEY") != "" {
		add(ModelProfile{
			ID:           "env:openrouter-default",
			Name:         "OpenRouter (env)",
			ProviderType: "openai",
			BaseURL:      "https://openrouter.ai/api/v1",
			Model:        "anthropic/claude-sonnet-4.5",
			APIKeyEnv:    "OPENROUTER_API_KEY",
			Vision:       true,
			Tools:        true,
			Source:       "env",
		})
	}
	if os.Getenv("OPENAI_API_KEY") != "" {
		add(ModelProfile{
			ID:           "env:openai-default",
			Name:         "OpenAI GPT-4o (env)",
			ProviderType: "openai",
			BaseURL:      "https://api.openai.com/v1",
			Model:        "gpt-4o",
			APIKeyEnv:    "OPENAI_API_KEY",
			Vision:       true,
			Tools:        true,
			Source:       "env",
		})
	}
	add(ModelProfile{
		ID:           "local:ollama",
		Name:         "Local Ollama (localhost:11434)",
		ProviderType: "openai",
		BaseURL:      "http://127.0.0.1:11434/v1",
		Model:        "qwen2.5vl:latest",
		Vision:       true,
		Tools:        true,
		Source:       "env",
	})
}

// CreateSession inserts a new persisted session.
func (s *Store) CreateSession(title, mode string, targets []string, modelID string) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	if strings.TrimSpace(title) == "" {
		title = "New Session"
	}
	if strings.TrimSpace(mode) == "" {
		mode = "computer-use"
	}
	if targets == nil {
		targets = []string{}
	}
	sess := Session{
		ID:        uuid.NewString()[:12],
		Title:     title,
		Mode:      mode,
		Targets:   targets,
		ModelID:   modelID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	tJSON, _ := json.Marshal(sess.Targets)
	_, err := s.db.Exec(
		`INSERT INTO sessions(id, title, mode, targets_json, model_id, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		sess.ID, sess.Title, sess.Mode, string(tJSON), sess.ModelID, sess.CreatedAt, sess.UpdatedAt,
	)
	return sess, err
}

// UpdateSession updates title, mode, targets, and model of a session.
func (s *Store) UpdateSession(sess Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.UpdatedAt = time.Now().UnixMilli()
	tJSON, _ := json.Marshal(sess.Targets)
	_, err := s.db.Exec(
		`UPDATE sessions SET title=?, mode=?, targets_json=?, model_id=?, updated_at=? WHERE id=?`,
		sess.Title, sess.Mode, string(tJSON), sess.ModelID, sess.UpdatedAt, sess.ID,
	)
	return err
}

// DeleteSession removes a session and all of its messages.
func (s *Store) DeleteSession(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`DELETE FROM messages WHERE session_id=?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id=?`, id)
	return err
}

// GetSession returns one session by ID.
func (s *Store) GetSession(id string) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT id, title, mode, targets_json, model_id, created_at, updated_at FROM sessions WHERE id=?`, id)
	return scanSession(row)
}

// ListSessions returns sessions ordered newest first.
func (s *Store) ListSessions(limit int) ([]Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT id, title, mode, targets_json, model_id, created_at, updated_at FROM sessions ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Session{}
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSession(r rowScanner) (Session, error) {
	var sess Session
	var tJSON string
	if err := r.Scan(&sess.ID, &sess.Title, &sess.Mode, &tJSON, &sess.ModelID, &sess.CreatedAt, &sess.UpdatedAt); err != nil {
		return Session{}, err
	}
	_ = json.Unmarshal([]byte(tJSON), &sess.Targets)
	if sess.Targets == nil {
		sess.Targets = []string{}
	}
	return sess, nil
}

// AppendMessage inserts a message and bumps the parent session updated_at timestamp.
func (s *Store) AppendMessage(msg Message) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg.ID == "" {
		msg.ID = uuid.NewString()[:12]
	}
	if msg.CreatedAt == 0 {
		msg.CreatedAt = time.Now().UnixMilli()
	}
	tcJSON, _ := json.Marshal(msg.ToolCalls)
	imgJSON, _ := json.Marshal(msg.Images)
	metaJSON, _ := json.Marshal(msg.Meta)
	_, err := s.db.Exec(
		`INSERT INTO messages(id, session_id, role, content, thinking, tool_calls_json, images_json, meta_json, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		msg.ID, msg.SessionID, msg.Role, msg.Content, msg.Thinking, string(tcJSON), string(imgJSON), string(metaJSON), msg.CreatedAt,
	)
	if err != nil {
		return Message{}, err
	}
	_, _ = s.db.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, msg.CreatedAt, msg.SessionID)
	return msg, nil
}

// UpdateMessage updates an existing message's content, thinking, or tool calls.
func (s *Store) UpdateMessage(msg Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tcJSON, _ := json.Marshal(msg.ToolCalls)
	imgJSON, _ := json.Marshal(msg.Images)
	metaJSON, _ := json.Marshal(msg.Meta)
	_, err := s.db.Exec(
		`UPDATE messages SET content=?, thinking=?, tool_calls_json=?, images_json=?, meta_json=? WHERE id=?`,
		msg.Content, msg.Thinking, string(tcJSON), string(imgJSON), string(metaJSON), msg.ID,
	)
	_, _ = s.db.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, time.Now().UnixMilli(), msg.SessionID)
	return err
}

// ListMessages returns all messages for a session in chronological order.
func (s *Store) ListMessages(sessionID string) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT id, session_id, role, content, thinking, tool_calls_json, images_json, meta_json, created_at FROM messages WHERE session_id=? ORDER BY created_at ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Message{}
	for rows.Next() {
		var m Message
		var tcJSON, imgJSON, metaJSON string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &m.Thinking, &tcJSON, &imgJSON, &metaJSON, &m.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tcJSON), &m.ToolCalls)
		_ = json.Unmarshal([]byte(imgJSON), &m.Images)
		_ = json.Unmarshal([]byte(metaJSON), &m.Meta)
		out = append(out, m)
	}
	return out, rows.Err()
}

// SaveSwarm inserts or updates a SwarmRun record.
func (s *Store) SaveSwarm(sw SwarmRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	if sw.CreatedAt == 0 {
		sw.CreatedAt = now
	}
	sw.UpdatedAt = now
	wJSON, _ := json.Marshal(sw.Workers)
	_, err := s.db.Exec(
		`INSERT INTO swarms(id, title, goal, strategy, mode, model_id, status, plan, summary, error, workers_json, created_at, updated_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		 title=excluded.title, status=excluded.status, plan=excluded.plan, summary=excluded.summary,
		 error=excluded.error, workers_json=excluded.workers_json, updated_at=excluded.updated_at`,
		sw.ID, sw.Title, sw.Goal, sw.Strategy, sw.Mode, sw.ModelID, sw.Status, sw.Plan, sw.Summary, sw.Error, string(wJSON), sw.CreatedAt, sw.UpdatedAt,
	)
	return err
}

// GetSwarm returns a single SwarmRun by ID.
func (s *Store) GetSwarm(id string) (SwarmRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT id, title, goal, strategy, mode, model_id, status, plan, summary, error, workers_json, created_at, updated_at FROM swarms WHERE id=?`, id)
	return scanSwarm(row)
}

// ListSwarms returns persisted swarm runs ordered newest first.
func (s *Store) ListSwarms(limit int) ([]SwarmRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, title, goal, strategy, mode, model_id, status, plan, summary, error, workers_json, created_at, updated_at FROM swarms ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []SwarmRun{}
	for rows.Next() {
		sw, err := scanSwarm(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	return out, rows.Err()
}

func scanSwarm(r rowScanner) (SwarmRun, error) {
	var sw SwarmRun
	var wJSON string
	if err := r.Scan(&sw.ID, &sw.Title, &sw.Goal, &sw.Strategy, &sw.Mode, &sw.ModelID, &sw.Status, &sw.Plan, &sw.Summary, &sw.Error, &wJSON, &sw.CreatedAt, &sw.UpdatedAt); err != nil {
		return SwarmRun{}, err
	}
	_ = json.Unmarshal([]byte(wJSON), &sw.Workers)
	if sw.Workers == nil {
		sw.Workers = []SwarmWorker{}
	}
	return sw, nil
}

// SaveModel inserts or updates a ModelProfile.
func (s *Store) SaveModel(m ModelProfile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		m.ID = "custom:" + uuid.NewString()[:8]
	}
	if m.IsDefault {
		_, _ = s.db.Exec(`UPDATE models SET is_default=0`)
	}
	_, err := s.db.Exec(
		`INSERT INTO models(id, name, provider_type, base_url, model, api_key_env, api_key, vision, tools, source, is_default)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		 name=excluded.name, provider_type=excluded.provider_type, base_url=excluded.base_url,
		 model=excluded.model, api_key_env=excluded.api_key_env, api_key=excluded.api_key,
		 vision=excluded.vision, tools=excluded.tools, source=excluded.source, is_default=excluded.is_default`,
		m.ID, m.Name, m.ProviderType, m.BaseURL, m.Model, m.APIKeyEnv, m.APIKey, boolInt(m.Vision), boolInt(m.Tools), m.Source, boolInt(m.IsDefault),
	)
	return err
}

// DeleteModel removes a model profile by ID.
func (s *Store) DeleteModel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM models WHERE id=?`, id)
	return err
}

// ListModels returns all stored model profiles (with raw API keys redacted in Public copy when requested).
func (s *Store) ListModels() ([]ModelProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, name, provider_type, base_url, model, api_key_env, api_key, vision, tools, source, is_default FROM models ORDER BY is_default DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ModelProfile{}
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ResolveModel fetches a model by ID, or returns the default model if id is empty.
func (s *Store) ResolveModel(id string) (ModelProfile, error) {
	models, err := s.ListModels()
	if err != nil {
		return ModelProfile{}, err
	}
	if len(models) == 0 {
		return ModelProfile{}, errors.New("no model profiles configured; add one in Settings")
	}
	if id != "" {
		for _, m := range models {
			if m.ID == id || m.Model == id {
				return m, nil
			}
		}
	}
	for _, m := range models {
		if m.IsDefault {
			return m, nil
		}
	}
	return models[0], nil
}

func scanModel(r rowScanner) (ModelProfile, error) {
	var m ModelProfile
	var vis, tools, def int
	if err := r.Scan(&m.ID, &m.Name, &m.ProviderType, &m.BaseURL, &m.Model, &m.APIKeyEnv, &m.APIKey, &vis, &tools, &m.Source, &def); err != nil {
		return ModelProfile{}, err
	}
	m.Vision = vis != 0
	m.Tools = tools != 0
	m.IsDefault = def != 0
	return m, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
