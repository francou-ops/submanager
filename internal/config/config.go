package config

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const DefaultAIPrompt = "Translate subtitles from {sourceLanguage} to natural {targetLanguage}, preserving tone, meaning, and speaker gender (masculine/feminine) consistently using surrounding context, without censoring. Adjust punctuation for natural readability. Keep every placeholder token like ⟦T0⟧ or ⟦NL⟧ unchanged in the appropriate position. Provide only the translated text as output, with no additional comments."

var SecretKeys = map[string]bool{
	"gemini_api_key":         true,
	"openai_api_key":         true,
	"libretranslate_api_key": true,
	"sonarr_api_key":         true,
	"radarr_api_key":         true,
}

var BoolKeys = map[string]bool{
	"auto_mode":                 true,
	"delete_source_after":       true,
	"ai_context_use_translated": true,
	"preserve_line_breaks":      true,
}

var Defaults = map[string]string{
	"auto_mode":                 "false",
	"daily_limit":               "40",
	"delete_source_after":       "true",
	"target_lang":               "es-MX",
	"media_root":                "/data",
	"anime_path_keywords":       "/anime/",
	"paused_until":              "",
	"pause_reason":              "",
	"translation_provider":      "gemini",
	"gemini_api_key":            "",
	"gemini_model":              "gemini-3.5-flash-lite",
	"openai_base_url":           "https://api.openai.com/v1",
	"openai_api_key":            "",
	"openai_model":              "gpt-4o-mini",
	"libretranslate_url":        "",
	"libretranslate_api_key":    "",
	"max_batch_size":            "20",
	"ai_context_before":         "3",
	"ai_context_after":          "3",
	"ai_context_use_translated": "true",
	"ai_temperature":            "0.2",
	"ai_prompt":                 DefaultAIPrompt,
	"preserve_line_breaks":      "true",
	"max_retries":               "2",
	"retry_delay":               "25",
	"retry_delay_multiplier":    "2",
	"request_timeout":           "300",
	"catalog_backend":           "auto",
	"sonarr_url":                "",
	"sonarr_api_key":            "",
	"sonarr_path_from":          "",
	"radarr_url":                "",
	"radarr_api_key":            "",
	"radarr_path_from":          "",
}

var EnvFallbacks = map[string]string{
	"target_lang":            "TARGET_LANG",
	"media_root":             "MEDIA_ROOT",
	"anime_path_keywords":    "ANIME_PATH_KEYWORDS",
	"translation_provider":   "TRANSLATION_PROVIDER",
	"gemini_api_key":         "GEMINI_API_KEY",
	"gemini_model":           "GEMINI_MODEL",
	"openai_base_url":        "OPENAI_BASE_URL",
	"openai_api_key":         "OPENAI_API_KEY",
	"openai_model":           "OPENAI_MODEL",
	"libretranslate_url":     "LIBRETRANSLATE_URL",
	"libretranslate_api_key": "LIBRETRANSLATE_API_KEY",
	"catalog_backend":        "CATALOG_BACKEND",
	"sonarr_url":             "SONARR_URL",
	"sonarr_api_key":         "SONARR_API_KEY",
	"sonarr_path_from":       "SONARR_PATH_FROM",
	"radarr_url":             "RADARR_URL",
	"radarr_api_key":         "RADARR_API_KEY",
	"radarr_path_from":       "RADARR_PATH_FROM",
}

type Store struct {
	DataDir string
	DB      *sql.DB
	mu      sync.Mutex
}

func NowStr() string   { return time.Now().Format("2006-01-02 15:04:05") }
func TodayStr() string { return time.Now().Format("2006-01-02") }

func OpenStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "submanager.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(DELETE)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{DataDir: dataDir, DB: db}
	if err := s.init(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init() error {
	schema := `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS probe_cache (
  file_path TEXT PRIMARY KEY, mtime REAL NOT NULL, size INTEGER NOT NULL,
  tracks_json TEXT NOT NULL, has_embedded_es INTEGER NOT NULL DEFAULT 0,
  best_en_index INTEGER, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  media_type INTEGER NOT NULL, media_id INTEGER NOT NULL,
  category TEXT NOT NULL, title TEXT NOT NULL, video_path TEXT NOT NULL,
  stream_index INTEGER, extracted_path TEXT, extracted_by_us INTEGER NOT NULL DEFAULT 0,
  source_lines INTEGER NOT NULL DEFAULT 0, target_path TEXT, target_lines INTEGER NOT NULL DEFAULT 0,
  lingarr_request_id INTEGER, status TEXT NOT NULL DEFAULT 'queued',
  message TEXT DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS daily_stats (day TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS stats_daily (
  day TEXT PRIMARY KEY, files INTEGER NOT NULL DEFAULT 0, lines INTEGER NOT NULL DEFAULT 0,
  chars INTEGER NOT NULL DEFAULT 0, movies INTEGER NOT NULL DEFAULT 0,
  episodes INTEGER NOT NULL DEFAULT 0, api_calls INTEGER NOT NULL DEFAULT 0, retries INTEGER NOT NULL DEFAULT 0
);`
	if _, err := s.DB.Exec(schema); err != nil {
		return err
	}

	existing := map[string]bool{}
	rows, err := s.DB.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			existing[name] = true
		}
	}
	_ = rows.Close()

	for _, col := range [][2]string{
		{"source_language", "TEXT"},
		{"lingarr_since_id", "INTEGER"},
		{"retry_after", "INTEGER NOT NULL DEFAULT 0"},
		{"transient_failures", "INTEGER NOT NULL DEFAULT 0"},
		{"model", "TEXT"},
		{"chars_translated", "INTEGER NOT NULL DEFAULT 0"},
		{"duration_sec", "REAL NOT NULL DEFAULT 0"},
		{"batches", "INTEGER NOT NULL DEFAULT 0"},
		{"retries", "INTEGER NOT NULL DEFAULT 0"},
		{"source_backend", "TEXT"},
	} {
		if !existing[col[0]] {
			_, _ = s.DB.Exec(fmt.Sprintf("ALTER TABLE jobs ADD COLUMN %s %s", col[0], col[1]))
		}
	}

	for k, v := range Defaults {
		_, _ = s.DB.Exec("INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)", k, v)
	}

	var cnt int
	_ = s.DB.QueryRow("SELECT COUNT(*) FROM stats_daily").Scan(&cnt)
	if cnt == 0 {
		_, _ = s.DB.Exec(`INSERT OR IGNORE INTO stats_daily (day, files, lines, chars, movies, episodes, api_calls, retries)
SELECT substr(updated_at,1,10), COUNT(*), COALESCE(SUM(source_lines),0), COALESCE(SUM(chars_translated),0),
       SUM(CASE WHEN media_type=1 THEN 1 ELSE 0 END), SUM(CASE WHEN media_type=3 THEN 1 ELSE 0 END), 0, 0
FROM jobs WHERE status='done' AND source_lines>0 GROUP BY substr(updated_at,1,10)`)
	}
	return nil
}

func (s *Store) Get(key string) string {
	var val string
	err := s.DB.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&val)
	if err == nil && val != "" {
		return val
	}
	if envName, ok := EnvFallbacks[key]; ok {
		if ev := strings.TrimSpace(os.Getenv(envName)); ev != "" {
			return ev
		}
	}
	if d, ok := Defaults[key]; ok {
		return d
	}
	return ""
}

func (s *Store) GetInt(key string, fallback int) int {
	n, err := strconv.Atoi(s.Get(key))
	if err != nil {
		return fallback
	}
	return n
}

func (s *Store) GetFloat(key string, fallback float64) float64 {
	f, err := strconv.ParseFloat(s.Get(key), 64)
	if err != nil {
		return fallback
	}
	return f
}

func (s *Store) GetBool(key string) bool {
	return strings.EqualFold(s.Get(key), "true")
}

func (s *Store) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.DB.Exec("INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)", key, value)
	return err
}

func (s *Store) SetBulk(updates map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)")
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	for k, v := range updates {
		if _, ok := Defaults[k]; !ok {
			continue
		}
		if _, err := stmt.Exec(k, v); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) PublicSettings() map[string]any {
	out := map[string]any{}
	for k := range Defaults {
		if k == "paused_until" || k == "pause_reason" {
			continue
		}
		if SecretKeys[k] {
			var dbVal string
			_ = s.DB.QueryRow("SELECT value FROM settings WHERE key = ?", k).Scan(&dbVal)
			eff := s.Get(k)
			out["has_"+k] = eff != ""
			src := "none"
			if dbVal != "" {
				src = "ui"
			} else if eff != "" {
				src = "env"
			}
			out[k+"_source"] = src
			continue
		}
		if BoolKeys[k] {
			out[k] = s.GetBool(k)
			continue
		}
		switch k {
		case "daily_limit", "max_batch_size", "ai_context_before", "ai_context_after",
			"max_retries", "retry_delay", "retry_delay_multiplier", "request_timeout":
			out[k] = s.GetInt(k, 0)
		case "ai_temperature":
			out[k] = s.GetFloat(k, 0.2)
		default:
			out[k] = s.Get(k)
		}
	}
	return out
}

func (s *Store) ProviderConfigured() bool {
	p := strings.ToLower(s.Get("translation_provider"))
	switch p {
	case "openai":
		return s.Get("openai_base_url") != "" && s.Get("openai_api_key") != ""
	case "libretranslate":
		return s.Get("libretranslate_url") != ""
	default:
		return s.Get("gemini_api_key") != ""
	}
}
