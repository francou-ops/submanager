import os
import sqlite3
from contextlib import closing
from datetime import datetime
from pathlib import Path
from typing import Any, Dict, List

DATA_DIR = Path(os.getenv("DATA_DIR", "/app/data"))
DB_PATH = DATA_DIR / "submanager.db"

DEFAULT_AI_PROMPT = (
    "Translate subtitles from {sourceLanguage} to natural {targetLanguage}, "
    "preserving tone, meaning, and speaker gender (masculine/feminine) consistently "
    "using surrounding context, without censoring. Adjust punctuation for natural "
    "readability. Keep every placeholder token like ⟦T0⟧ or ⟦NL⟧ unchanged in the "
    "appropriate position. Provide only the translated text as output, with no "
    "additional comments."
)

# Settings stored in SQLite (with optional env-var bootstrap if empty).
SECRET_KEYS = ("gemini_api_key", "sonarr_api_key", "radarr_api_key")

SETTING_DEFAULTS: Dict[str, str] = {
    # General
    "auto_mode": "false",
    "daily_limit": "40",
    "delete_source_after": "true",
    "target_lang": "es-MX",
    "media_root": "/data",
    "anime_path_keywords": "/anime/",
    "paused_until": "",
    "pause_reason": "",
    # Gemini
    "gemini_api_key": "",
    "gemini_model": "gemini-3.5-flash-lite",
    "max_batch_size": "20",
    "ai_context_before": "3",
    "ai_context_after": "3",
    "ai_context_use_translated": "true",
    "ai_temperature": "0.2",
    "ai_prompt": DEFAULT_AI_PROMPT,
    "preserve_line_breaks": "true",
    "max_retries": "2",
    "retry_delay": "25",
    "retry_delay_multiplier": "2",
    "request_timeout": "300",
    # Catalog (Sonarr / Radarr)
    "catalog_backend": "auto",  # auto | arr | fs
    "sonarr_url": "",
    "sonarr_api_key": "",
    "sonarr_path_from": "",
    "radarr_url": "",
    "radarr_api_key": "",
    "radarr_path_from": "",
}

ENV_FALLBACKS: Dict[str, str] = {
    "target_lang": "TARGET_LANG",
    "media_root": "MEDIA_ROOT",
    "anime_path_keywords": "ANIME_PATH_KEYWORDS",
    "gemini_api_key": "GEMINI_API_KEY",
    "gemini_model": "GEMINI_MODEL",
    "catalog_backend": "CATALOG_BACKEND",
    "sonarr_url": "SONARR_URL",
    "sonarr_api_key": "SONARR_API_KEY",
    "sonarr_path_from": "SONARR_PATH_FROM",
    "radarr_url": "RADARR_URL",
    "radarr_api_key": "RADARR_API_KEY",
    "radarr_path_from": "RADARR_PATH_FROM",
}

BOOL_KEYS = {
    "auto_mode",
    "delete_source_after",
    "ai_context_use_translated",
    "preserve_line_breaks",
}

INT_BOUNDS = {
    "daily_limit": (1, 500),
    "max_batch_size": (1, 100),
    "ai_context_before": (0, 10),
    "ai_context_after": (0, 10),
    "max_retries": (0, 5),
    "retry_delay": (1, 300),
    "retry_delay_multiplier": (1, 5),
    "request_timeout": (15, 600),
}

FLOAT_BOUNDS = {
    "ai_temperature": (0.0, 1.5),
}


def now_str() -> str:
    return datetime.now().strftime("%Y-%m-%d %H:%M:%S")


def today_str() -> str:
    return datetime.now().strftime("%Y-%m-%d")


def get_db() -> sqlite3.Connection:
    DATA_DIR.mkdir(parents=True, exist_ok=True)
    con = sqlite3.connect(DB_PATH, timeout=15)
    con.row_factory = sqlite3.Row
    return con


def init_db() -> None:
    with closing(get_db()) as con, con:
        # Keep journal_mode=DELETE (no persistent WAL file churn on low-endurance SSDs).
        con.executescript(
            """
            CREATE TABLE IF NOT EXISTS settings (
                key TEXT PRIMARY KEY,
                value TEXT NOT NULL
            );
            CREATE TABLE IF NOT EXISTS probe_cache (
                file_path TEXT PRIMARY KEY,
                mtime REAL NOT NULL,
                size INTEGER NOT NULL,
                tracks_json TEXT NOT NULL,
                has_embedded_es INTEGER NOT NULL DEFAULT 0,
                best_en_index INTEGER,
                updated_at TEXT NOT NULL
            );
            CREATE TABLE IF NOT EXISTS jobs (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                media_type INTEGER NOT NULL,
                media_id INTEGER NOT NULL,
                category TEXT NOT NULL,
                title TEXT NOT NULL,
                video_path TEXT NOT NULL,
                stream_index INTEGER,
                extracted_path TEXT,
                extracted_by_us INTEGER NOT NULL DEFAULT 0,
                source_lines INTEGER NOT NULL DEFAULT 0,
                target_path TEXT,
                target_lines INTEGER NOT NULL DEFAULT 0,
                lingarr_request_id INTEGER,
                status TEXT NOT NULL DEFAULT 'queued',
                message TEXT DEFAULT '',
                created_at TEXT NOT NULL,
                updated_at TEXT NOT NULL
            );
            CREATE TABLE IF NOT EXISTS daily_stats (
                day TEXT PRIMARY KEY,
                count INTEGER NOT NULL DEFAULT 0
            );
            CREATE TABLE IF NOT EXISTS stats_daily (
                day TEXT PRIMARY KEY,
                files INTEGER NOT NULL DEFAULT 0,
                lines INTEGER NOT NULL DEFAULT 0,
                chars INTEGER NOT NULL DEFAULT 0,
                movies INTEGER NOT NULL DEFAULT 0,
                episodes INTEGER NOT NULL DEFAULT 0,
                api_calls INTEGER NOT NULL DEFAULT 0,
                retries INTEGER NOT NULL DEFAULT 0
            );
            CREATE TABLE IF NOT EXISTS stats_meta (
                key TEXT PRIMARY KEY,
                value TEXT NOT NULL
            );
            """
        )

        # Idempotent column upgrades for existing SubManager databases.
        existing_cols = {row["name"] for row in con.execute("PRAGMA table_info(jobs)")}
        for name, kind in (
            ("source_language", "TEXT"),
            ("lingarr_since_id", "INTEGER"),
            ("retry_after", "INTEGER NOT NULL DEFAULT 0"),
            ("transient_failures", "INTEGER NOT NULL DEFAULT 0"),
            ("model", "TEXT"),
            ("chars_translated", "INTEGER NOT NULL DEFAULT 0"),
            ("duration_sec", "REAL NOT NULL DEFAULT 0"),
            ("batches", "INTEGER NOT NULL DEFAULT 0"),
            ("retries", "INTEGER NOT NULL DEFAULT 0"),
            ("source_backend", "TEXT"),
        ):
            if name not in existing_cols:
                con.execute(f"ALTER TABLE jobs ADD COLUMN {name} {kind}")

        for key, default in SETTING_DEFAULTS.items():
            con.execute("INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)", (key, default))

        # Backfill stats_daily once from existing completed jobs if empty.
        has_stats = con.execute("SELECT COUNT(*) FROM stats_daily").fetchone()[0]
        if not has_stats:
            rows = con.execute(
                """SELECT substr(updated_at, 1, 10) AS day,
                          COUNT(*) AS files,
                          COALESCE(SUM(source_lines), 0) AS lines,
                          COALESCE(SUM(chars_translated), 0) AS chars,
                          SUM(CASE WHEN media_type = 1 THEN 1 ELSE 0 END) AS movies,
                          SUM(CASE WHEN media_type = 3 THEN 1 ELSE 0 END) AS episodes
                   FROM jobs
                   WHERE status = 'done' AND source_lines > 0
                   GROUP BY day"""
            ).fetchall()
            for r in rows:
                if r["day"]:
                    con.execute(
                        """INSERT OR IGNORE INTO stats_daily
                           (day, files, lines, chars, movies, episodes, api_calls, retries)
                           VALUES (?, ?, ?, ?, ?, ?, 0, 0)""",
                        (r["day"], r["files"], r["lines"], r["chars"], r["movies"], r["episodes"]),
                    )


def get_setting(key: str, default: str = "") -> str:
    fallback = default if default != "" else SETTING_DEFAULTS.get(key, "")
    with closing(get_db()) as con:
        row = con.execute("SELECT value FROM settings WHERE key = ?", (key,)).fetchone()
    val = row["value"] if row else ""
    if val != "":
        return val
    env_name = ENV_FALLBACKS.get(key)
    if env_name:
        env_val = os.getenv(env_name, "").strip()
        if env_val:
            return env_val
    return fallback


def set_setting(key: str, value: str) -> None:
    with closing(get_db()) as con, con:
        con.execute("INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)", (key, str(value)))


def set_settings_bulk(updates: Dict[str, Any]) -> None:
    items: List[tuple[str, str]] = []
    for k, v in updates.items():
        if k not in SETTING_DEFAULTS:
            continue
        if k in BOOL_KEYS:
            val = "true" if str(v).lower() in ("true", "1", "yes", "on") or v is True else "false"
        elif k in INT_BOUNDS:
            lo, hi = INT_BOUNDS[k]
            val = str(max(lo, min(hi, int(v))))
        elif k in FLOAT_BOUNDS:
            lo, hi = FLOAT_BOUNDS[k]
            val = f"{max(lo, min(hi, float(v))):.2f}".rstrip("0").rstrip(".") or "0"
        else:
            val = str(v).strip()
        items.append((k, val))
    if not items:
        return
    with closing(get_db()) as con, con:
        con.executemany("INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)", items)


def get_all_settings_public() -> Dict[str, Any]:
    """Returns settings safe to expose to the browser (API keys are masked)."""
    out: Dict[str, Any] = {}
    for key in SETTING_DEFAULTS:
        if key in ("paused_until", "pause_reason"):
            continue
        if key in SECRET_KEYS:
            val = get_setting(key, "")
            out[f"has_{key}"] = bool(val)
            # Only note if key came from env when DB value is empty
            with closing(get_db()) as con:
                row = con.execute("SELECT value FROM settings WHERE key = ?", (key,)).fetchone()
            db_has = bool(row and row["value"])
            out[f"{key}_source"] = "ui" if db_has else ("env" if val else "none")
            continue
        raw = get_setting(key)
        if key in BOOL_KEYS:
            out[key] = raw.lower() == "true"
        elif key in INT_BOUNDS:
            try:
                out[key] = int(raw)
            except ValueError:
                out[key] = int(SETTING_DEFAULTS[key])
        elif key in FLOAT_BOUNDS:
            try:
                out[key] = float(raw)
            except ValueError:
                out[key] = float(SETTING_DEFAULTS[key])
        else:
            out[key] = raw
    out["configured"] = {
        "gemini": out.get("has_gemini_api_key", False),
        "sonarr": bool(out.get("sonarr_url") and out.get("has_sonarr_api_key")),
        "radarr": bool(out.get("radarr_url") and out.get("has_radarr_api_key")),
    }
    return out


def get_translator_config() -> Dict[str, Any]:
    return {
        "api_key": get_setting("gemini_api_key"),
        "model": get_setting("gemini_model", "gemini-3.5-flash-lite"),
        "target_lang": get_setting("target_lang", "es-MX"),
        "max_batch_size": max(1, min(100, int(get_setting("max_batch_size", "20")))),
        "context_before": max(0, min(10, int(get_setting("ai_context_before", "3")))),
        "context_after": max(0, min(10, int(get_setting("ai_context_after", "3")))),
        "context_use_translated": get_setting("ai_context_use_translated", "true").lower() == "true",
        "temperature": max(0.0, min(1.5, float(get_setting("ai_temperature", "0.2")))),
        "prompt": get_setting("ai_prompt", DEFAULT_AI_PROMPT),
        "preserve_line_breaks": get_setting("preserve_line_breaks", "true").lower() == "true",
        "max_retries": max(0, min(5, int(get_setting("max_retries", "2")))),
        "retry_delay": max(1, min(300, int(get_setting("retry_delay", "25")))),
        "retry_delay_multiplier": max(1, min(5, int(get_setting("retry_delay_multiplier", "2")))),
        "request_timeout": max(15, min(600, int(get_setting("request_timeout", "300")))),
    }
