import asyncio
import hashlib
import json
import logging
import os
import re
import sqlite3
import subprocess
import time
from collections import defaultdict, deque
from contextlib import closing
from datetime import datetime, timedelta
from pathlib import Path
from tempfile import NamedTemporaryFile, TemporaryDirectory
from threading import Lock
from typing import Any, Dict, List, Optional
from zoneinfo import ZoneInfo

from fastapi import FastAPI, HTTPException
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import FileResponse
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, Field

from .catalog import VIDEO_EXTS, load_catalog, test_arr_connection
from .config import (
    DATA_DIR,
    SECRET_KEYS,
    get_all_settings_public,
    get_db,
    get_setting,
    get_translator_config,
    init_db,
    now_str,
    set_setting,
    set_settings_bulk,
    today_str,
)
from .gemini_translator import (
    GeminiBatchFormatError,
    GeminiError,
    GeminiQuotaError,
    GeminiTemporaryError,
    clear_checkpoint,
    test_gemini_connection,
    translate_subtitle_file,
)

TRANSIENT_RETRY_DELAYS = (15, 30, 60, 120)
FFMPEG_LOCK = Lock()
logger = logging.getLogger("uvicorn.error")

TEXT_CODECS = {"ass", "ssa", "subrip", "srt", "webvtt", "mov_text"}
ES_SUB_MARKERS = (".es-mx.", ".es.", ".spa.", ".es-es.", ".es-la.", ".es-419.", ".lat.", ".spl.")
EN_SUB_MARKERS = (".en.", ".eng.", ".en-us.", ".en-gb.")
SUB_EXTS = (".srt", ".ass", ".ssa", ".vtt")

BAD_TITLE_RE = re.compile(
    r"\b(sign|signs|song|songs|s&s|forced|commentary|karaoke|lyric|lyrics|op/ed|oped|credit|credits|title)\b",
    re.I,
)
PENALTY_TITLE_RE = re.compile(r"\b(dub|dubtitle|sdh|cc|hearing|impaired)\b", re.I)
GOOD_TITLE_RE = re.compile(r"\b(full|dialogue|dialog|japanese|jap|main|complete|honorific|normal|standard)\b", re.I)
SIGN_STYLE_RE = re.compile(r"(sign|song|op|ed|romaji|kanji|kara|lyric|title|credit|note|caption)", re.I)
SIGN_TAG_RE = re.compile(r"\\(pos|move|org|clip|iclip|an8|fad|k|kf|ko)\b", re.I)
OP_ED_KARA_STYLE_RE = re.compile(
    r"(^|[^a-z])(op|ed|opening|ending|romaji|kanji|kara|karaoke|credit|credits|staff|logo|eyecatch)([^a-z]|$)",
    re.I,
)
ASS_VECTOR_DRAW_RE = re.compile(r"\\p[1-9]\b", re.I)
ASS_FX_TAG_RE = re.compile(r"\\(pos|move|org|clip|iclip|frz|fscx|fscy|fad|k|kf|ko)\b", re.I)
ASS_LEADING_TAGS_RE = re.compile(r"^((?:\{[^}]*\})+)")
STRAY_ARTIFACT_RE = re.compile(r"([?!])([a-z])(?=\s*(?:\\N|$))")

LANG_MAP = {
    "eng": "en", "en": "en", "en-us": "en", "en-gb": "en",
    "por": "pt", "pt": "pt", "pt-br": "pt", "pt-pt": "pt", "pob": "pt",
    "fre": "fr", "fra": "fr", "fr": "fr",
    "ita": "it", "it": "it",
    "jpn": "ja", "ja": "ja",
    "ger": "de", "deu": "de", "de": "de",
}
LANG_PRIORITY = {"en": 500, "pt": 300, "fr": 220, "it": 220, "ja": 180, "de": 120}

app = FastAPI(title="SubManager")
cors_origins = [o.strip() for o in os.getenv("CORS_ORIGINS", "*").split(",") if o.strip()]
app.add_middleware(
    CORSMiddleware,
    allow_origins=cors_origins or ["*"],
    allow_methods=["*"],
    allow_headers=["*"],
)


def get_translated_today() -> int:
    with closing(get_db()) as con:
        row = con.execute("SELECT count FROM daily_stats WHERE day = ?", (today_str(),)).fetchone()
    return int(row["count"]) if row else 0


def target_sub_markers() -> tuple[str, ...]:
    tlang = get_setting("target_lang", "es-MX").strip().lower()
    if tlang.startswith("es"):
        return ES_SUB_MARKERS
    short = tlang.split("-")[0]
    markers = {f".{tlang}.", f".{short}."}
    return tuple(sorted(markers))


def find_external_subs(video_path: str) -> Dict[str, Optional[str]]:
    vp = Path(video_path)
    stem_lower = vp.stem.lower()
    target_markers = target_sub_markers()
    es_sub = None
    en_sub = None
    try:
        for f in vp.parent.iterdir():
            if not f.is_file():
                continue
            nl = f.name.lower()
            if not nl.startswith(stem_lower) or f.suffix.lower() not in SUB_EXTS:
                continue
            tail = nl[len(stem_lower):]
            if not tail.startswith("."):
                continue
            if any(m in tail for m in target_markers):
                es_sub = str(f)
            elif any(m in tail for m in EN_SUB_MARKERS):
                en_sub = str(f)
    except OSError:
        pass
    return {"es": es_sub, "en": en_sub}


def count_subtitle_lines(sub_path: str) -> int:
    p = Path(sub_path)
    if not p.exists():
        return 0
    ext = p.suffix.lower()
    try:
        text = p.read_text(encoding="utf-8-sig", errors="replace")
    except OSError:
        return 0
    if ext in (".ass", ".ssa"):
        return sum(1 for ln in text.splitlines() if ln.startswith("Dialogue:"))
    return sum(1 for ln in text.splitlines() if "-->" in ln)


def clean_subtitle_artifacts(sub_path: str) -> int:
    """Strictly removes stray single lowercase tokens glued after ? or ! (e.g. '?!x' -> '?!')."""
    p = Path(sub_path)
    if not p.exists():
        return 0
    ext = p.suffix.lower()
    try:
        raw = p.read_text(encoding="utf-8-sig", errors="replace")
    except OSError:
        return 0

    lines = raw.splitlines(keepends=True)
    fixed = 0
    out_lines = []
    for ln in lines:
        if ext in (".ass", ".ssa"):
            if ln.startswith("Dialogue:"):
                parts = ln.split(",", 9)
                if len(parts) == 10:
                    body = parts[9]
                    cleaned = STRAY_ARTIFACT_RE.sub(r"\1", body)
                    if cleaned != body:
                        fixed += 1
                        parts[9] = cleaned
                        ln = ",".join(parts)
        else:
            if "-->" not in ln and not ln.strip().isdigit():
                cleaned = STRAY_ARTIFACT_RE.sub(r"\1", ln)
                if cleaned != ln:
                    fixed += 1
                    ln = cleaned
        out_lines.append(ln)

    if fixed > 0:
        p.write_text("".join(out_lines), encoding="utf-8")
    return fixed


def next_gemini_quota_reset() -> datetime:
    """Google AI Studio resets daily free-tier quotas at midnight Pacific Time."""
    local_tz = ZoneInfo(os.getenv("TZ", "UTC"))
    la_tz = ZoneInfo("America/Los_Angeles")
    now_la = datetime.now(la_tz)
    next_midnight_la = (now_la + timedelta(days=1)).replace(hour=0, minute=5, second=0, microsecond=0)
    return next_midnight_la.astimezone(local_tz).replace(tzinfo=None)


def get_pause_info() -> Dict[str, Any]:
    raw = get_setting("paused_until", "")
    reason = get_setting("pause_reason", "")
    if not raw:
        return {"paused": False, "paused_until": "", "pause_reason": "", "resume_in": ""}
    try:
        until = datetime.fromisoformat(raw)
    except ValueError:
        set_setting("paused_until", "")
        set_setting("pause_reason", "")
        return {"paused": False, "paused_until": "", "pause_reason": "", "resume_in": ""}
    now = datetime.now()
    if now >= until:
        set_setting("paused_until", "")
        set_setting("pause_reason", "")
        return {"paused": False, "paused_until": "", "pause_reason": "", "resume_in": ""}
    secs = int((until - now).total_seconds())
    hrs, rem = divmod(secs, 3600)
    mins = rem // 60
    resume_in = f"{hrs}h {mins}m" if hrs > 0 else f"{max(1, mins)}m"
    return {
        "paused": True,
        "paused_until": until.strftime("%Y-%m-%d %H:%M"),
        "pause_reason": reason or "Límite de cuota de Gemini alcanzado",
        "resume_in": resume_in,
    }


def detect_text_language(sample_text: str, fallback: str = "en") -> str:
    if not sample_text:
        return fallback
    if sum(1 for ch in sample_text if "\u3040" <= ch <= "\u30ff") >= 15:
        return "ja"
    low = " " + re.sub(r"[^a-záéíóúñçãõâêîôûàèìòùäöüß]+", " ", sample_text.lower()) + " "
    scores = {
        "en": sum(low.count(w) for w in (" the ", " you ", " that ", " what ", " this ", " is ", " are ", " have ", " not ")),
        "pt": sum(low.count(w) for w in (" você ", " não ", " está ", " para ", " isso ", " com ", " uma ", " mais ", " aqui ")),
        "fr": sum(low.count(w) for w in (" vous ", " pas ", " est ", " que ", " les ", " des ", " une ", " dans ", " pour ")),
        "it": sum(low.count(w) for w in (" che ", " non ", " sono ", " per ", " questo ", " una ", " cosa ", " sei ")),
        "de": sum(low.count(w) for w in (" ich ", " nicht ", " das ", " ist ", " und ", " sie ", " ein ", " was ")),
    }
    best_lang, best_val = max(scores.items(), key=lambda x: x[1])
    return best_lang if best_val >= 8 else fallback


def inspect_track_content(video_path: str, stream_index: int, codec: str, fallback_lang: str) -> Dict[str, Any]:
    fmt = "ass" if codec in ("ass", "ssa") else "srt"
    cmd = ["ffmpeg", "-nostdin", "-v", "error", "-i", video_path, "-map", f"0:{stream_index}", "-f", fmt, "pipe:1"]
    try:
        with FFMPEG_LOCK:
            res = subprocess.run(cmd, capture_output=True, text=True, errors="replace", timeout=25)
        if res.returncode != 0:
            return {"dialogue_lines": None, "detected_lang": fallback_lang}
        lines = res.stdout.splitlines()
        dialogue_lines = 0
        sample_chunks: List[str] = []
        if fmt == "ass":
            for ln in lines:
                if not ln.startswith("Dialogue:"):
                    continue
                parts = ln.split(",", 9)
                if len(parts) < 10:
                    continue
                style = parts[3]
                raw_txt = parts[9]
                if SIGN_STYLE_RE.search(style) or SIGN_TAG_RE.search(raw_txt) or ASS_VECTOR_DRAW_RE.search(raw_txt):
                    continue
                clean = re.sub(r"\{[^}]*\}", "", raw_txt).replace(r"\N", " ").strip()
                if len(clean) >= 2:
                    dialogue_lines += 1
                    if len(sample_chunks) < 60:
                        sample_chunks.append(clean)
        else:
            for line in lines:
                text = line.strip()
                if re.match(r"^\d{2}:\d{2}:\d{2},\d{3}\s+-->", text):
                    dialogue_lines += 1
                elif text and not text.isdigit() and len(sample_chunks) < 60:
                    sample_chunks.append(text)
        detected = detect_text_language(" ".join(sample_chunks), fallback_lang)
        return {"dialogue_lines": dialogue_lines, "detected_lang": detected}
    except (OSError, subprocess.TimeoutExpired):
        return {"dialogue_lines": None, "detected_lang": fallback_lang}


def score_source_track(t: Dict[str, Any]) -> int:
    lang_code = t.get("source_lang") or "en"
    score = LANG_PRIORITY.get(lang_code, 80)
    title = (t.get("title") or "").strip()
    codec = (t.get("codec") or "").lower()
    forced = bool(t.get("forced"))
    comment = bool(t.get("comment"))
    default = bool(t.get("default"))
    real_lines = t.get("dialogue_lines")

    if codec in ("ass", "ssa"):
        score += 15
    elif codec in ("subrip", "srt"):
        score += 12
    if comment:
        score -= 1500
    if real_lines is not None:
        if real_lines >= 150:
            score += 400
            if forced:
                score -= 100
        elif real_lines < 80:
            score -= 1500
    else:
        if forced:
            score -= 1000
        if title and BAD_TITLE_RE.search(title):
            score -= 1000
        frames = t.get("frames") or 0
        if frames >= 180:
            score += 150
        elif 0 < frames < 90:
            score -= 400
    if title and PENALTY_TITLE_RE.search(title):
        score -= 200
    if title and GOOD_TITLE_RE.search(title):
        score += 120
    if default and not forced:
        score += 30
    return score


def track_source_language(track: Dict[str, Any]) -> str:
    measured = track.get("source_lang")
    if isinstance(measured, str):
        measured = measured.strip().lower().replace("_", "-")
        if measured != "und" and re.fullmatch(r"[a-z]{2,3}(?:-[a-z0-9]{2,8})*", measured):
            return LANG_MAP.get(measured, measured)
    tag = track.get("lang")
    lang = tag.strip().lower().replace("_", "-") if isinstance(tag, str) else ""
    if not re.fullmatch(r"[a-z]{2,3}(?:-[a-z0-9]{2,8})*", lang):
        lang = "und"
    title = track.get("title")
    title = title.lower() if isinstance(title, str) else ""
    if lang in ("und", "jpn", "ja") and any(
        word in title for word in ("english", "full", "dialogue", "dialog", "subtitle", "subs")
    ):
        return "en"
    return LANG_MAP.get(lang, "en" if lang == "und" else lang[:2])


def decode_cached_tracks(raw: str, best_index: Optional[int]) -> List[Dict[str, Any]]:
    tracks = json.loads(raw)
    if not isinstance(tracks, list):
        raise ValueError("Caché de pistas inválida")
    indexes = set()
    for track in tracks:
        if not isinstance(track, dict):
            raise ValueError("Caché de pistas inválida")
        index = track.get("index")
        codec = track.get("codec")
        if (type(index) is not int or index < 0 or index in indexes
                or not isinstance(codec, str) or codec not in TEXT_CODECS):
            raise ValueError("Pista inválida en caché")
        indexes.add(index)
        track["source_lang"] = track_source_language(track)
    if best_index is not None and best_index not in indexes:
        raise ValueError("La pista seleccionada ya no existe en la caché")
    return tracks


def probe_video_tracks(video_path: str) -> Dict[str, Any]:
    vp = Path(video_path)
    if not vp.exists():
        return {"tracks": [], "has_embedded_es": False, "best_en_index": None}

    st = vp.stat()
    with closing(get_db()) as con:
        cached = con.execute(
            "SELECT mtime, size, tracks_json, has_embedded_es, best_en_index, updated_at FROM probe_cache WHERE file_path = ?",
            (video_path,),
        ).fetchone()
    if cached and abs(cached["mtime"] - st.st_mtime) < 1 and cached["size"] == st.st_size:
        try:
            cached_tracks = decode_cached_tracks(cached["tracks_json"], cached["best_en_index"])
            failed_inspection = any(t.get("inspection_failed") for t in cached_tracks)
            legacy_empty = not cached_tracks and not cached["has_embedded_es"]
            retry_needed = failed_inspection or legacy_empty
            if not retry_needed or (datetime.now() - datetime.fromisoformat(cached["updated_at"])).total_seconds() < 300:
                return {
                    "tracks": cached_tracks,
                    "has_embedded_es": bool(cached["has_embedded_es"]),
                    "best_en_index": cached["best_en_index"],
                }
        except (ValueError, TypeError):
            pass

    cmd = [
        "ffprobe", "-v", "error", "-select_streams", "s",
        "-show_entries", "stream=index,codec_name:stream_disposition=default,forced,comment:stream_tags=language,title,NUMBER_OF_FRAMES,NUMBER_OF_FRAMES-eng",
        "-of", "json", video_path,
    ]
    tracks: List[Dict[str, Any]] = []
    has_embedded_es = False
    metadata_ok = False
    tlang_prefix = get_setting("target_lang", "es-MX").strip().lower().split("-")[0]
    embedded_target_langs = {"spa", "es", "es-mx", "es-419", "es-es", "spl"} if tlang_prefix == "es" else {tlang_prefix}
    try:
        res = subprocess.run(cmd, capture_output=True, text=True, timeout=20)
        if res.returncode == 0 and res.stdout.strip():
            data = json.loads(res.stdout)
            for s in data["streams"]:
                codec = (s.get("codec_name") or "").lower()
                tags = s.get("tags") or {}
                disp = s.get("disposition") or {}
                lang = (tags.get("language") or tags.get("LANGUAGE") or "und").lower()
                title = tags.get("title") or tags.get("TITLE") or ""
                frames_raw = tags.get("NUMBER_OF_FRAMES") or tags.get("NUMBER_OF_FRAMES-eng") or "0"
                try:
                    frames = int(str(frames_raw).strip())
                except ValueError:
                    frames = 0
                if lang in embedded_target_langs and not disp.get("forced"):
                    has_embedded_es = True
                    continue
                if codec in TEXT_CODECS:
                    t = {
                        "index": s["index"],
                        "codec": codec,
                        "lang": lang,
                        "source_lang": track_source_language({"lang": lang, "title": title}),
                        "title": title,
                        "default": bool(disp.get("default")),
                        "forced": bool(disp.get("forced")),
                        "comment": bool(disp.get("comment")),
                        "frames": frames,
                        "dialogue_lines": None,
                    }
                    t["score"] = score_source_track(t)
                    tracks.append(t)
            metadata_ok = True
    except (OSError, subprocess.TimeoutExpired, ValueError, TypeError, KeyError, AttributeError):
        pass
    if not metadata_ok:
        return {"tracks": [], "has_embedded_es": False, "best_en_index": None}

    tracks.sort(key=lambda x: (x["score"], x.get("frames", 0), -x["index"]), reverse=True)
    if tracks and (tracks[0]["score"] < 100 or tracks[0]["source_lang"] != "en"):
        for t in tracks:
            if t["comment"]:
                continue
            info = inspect_track_content(video_path, t["index"], t["codec"], t["source_lang"])
            t["dialogue_lines"] = info["dialogue_lines"]
            if info["dialogue_lines"] is None:
                t["inspection_failed"] = True
            t["source_lang"] = track_source_language({**t, "source_lang": info["detected_lang"]})
            t["score"] = score_source_track(t)
        tracks.sort(key=lambda x: (x["score"], x.get("dialogue_lines") or 0, -x["index"]), reverse=True)

    best_en = tracks[0]["index"] if tracks and tracks[0]["score"] > 0 else None
    with closing(get_db()) as con, con:
        con.execute(
            """INSERT OR REPLACE INTO probe_cache
               (file_path, mtime, size, tracks_json, has_embedded_es, best_en_index, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?)""",
            (video_path, st.st_mtime, st.st_size, json.dumps(tracks), int(has_embedded_es), best_en, now_str()),
        )
    return {"tracks": tracks, "has_embedded_es": has_embedded_es, "best_en_index": best_en}


def get_active_job_map() -> Dict[str, Dict[str, Any]]:
    with closing(get_db()) as con:
        rows = con.execute(
            "SELECT * FROM jobs WHERE status IN ('queued','extracting','translating') ORDER BY id DESC"
        ).fetchall()
    return {f"{r['media_type']}:{r['media_id']}": dict(r) for r in rows}


def build_library(probe_missing: bool = True) -> Dict[str, Any]:
    active_map = get_active_job_map()
    catalog = load_catalog()

    anime_list = []
    series_list = []
    pending_anime = 0
    pending_series = 0

    for sh in catalog["shows"]:
        cat = sh["category"]
        seasons_out = []
        show_missing = 0
        show_total = 0

        for se in sh["seasons"]:
            eps_out = []
            season_missing = 0
            for ep in se["episodes"]:
                show_total += 1
                vpath = ep["video_path"]
                ext_subs = find_external_subs(vpath) if vpath else {"es": None, "en": None}
                has_es = bool(ext_subs["es"])
                tracks: List[Dict[str, Any]] = []
                best_en = None
                has_emb_es = False
                if vpath and not has_es and probe_missing:
                    pr = probe_video_tracks(vpath)
                    tracks = pr["tracks"]
                    best_en = pr["best_en_index"]
                    has_emb_es = pr["has_embedded_es"]
                    if has_emb_es:
                        has_es = True

                job = active_map.get(f"3:{ep['id']}")
                if job:
                    st = job["status"]
                elif has_es:
                    st = "done"
                elif ext_subs["en"] or best_en is not None:
                    st = "missing"
                    season_missing += 1
                else:
                    st = "no_en"

                eps_out.append(
                    {
                        "id": ep["id"],
                        "episode_number": ep["episode_number"],
                        "title": ep["title"],
                        "video_path": vpath,
                        "status": st,
                        "has_external_en": bool(ext_subs["en"]),
                        "has_embedded_es": has_emb_es,
                        "tracks": tracks,
                        "best_en_index": best_en,
                        "job_message": job["message"] if job else "",
                    }
                )
            show_missing += season_missing
            seasons_out.append(
                {
                    "id": se["id"],
                    "season_number": se["season_number"],
                    "missing": season_missing,
                    "total": len(eps_out),
                    "episodes": eps_out,
                }
            )

        entry = {
            "id": sh["id"],
            "title": sh["title"],
            "category": cat,
            "missing": show_missing,
            "total": show_total,
            "seasons": seasons_out,
        }
        if cat == "anime":
            pending_anime += show_missing
            anime_list.append(entry)
        else:
            pending_series += show_missing
            series_list.append(entry)

    movies_out = []
    pending_movies = 0
    for mv in catalog["movies"]:
        vpath = mv["video_path"]
        ext_subs = find_external_subs(vpath) if vpath else {"es": None, "en": None}
        has_es = bool(ext_subs["es"])
        tracks = []
        best_en = None
        has_emb_es = False
        if vpath and not has_es and probe_missing:
            pr = probe_video_tracks(vpath)
            tracks = pr["tracks"]
            best_en = pr["best_en_index"]
            has_emb_es = pr["has_embedded_es"]
            if has_emb_es:
                has_es = True

        job = active_map.get(f"1:{mv['id']}")
        if job:
            st = job["status"]
        elif has_es:
            st = "done"
        elif ext_subs["en"] or best_en is not None:
            st = "missing"
            pending_movies += 1
        else:
            st = "no_en"

        movies_out.append(
            {
                "id": mv["id"],
                "title": mv["title"],
                "video_path": vpath,
                "status": st,
                "has_external_en": bool(ext_subs["en"]),
                "has_embedded_es": has_emb_es,
                "tracks": tracks,
                "best_en_index": best_en,
                "job_message": job["message"] if job else "",
            }
        )

    return {
        "anime": anime_list,
        "series": series_list,
        "movies": movies_out,
        "sources": catalog["sources"],
        "catalog_errors": catalog["errors"],
        "counts": {
            "pending_anime": pending_anime,
            "pending_series": pending_series,
            "pending_movies": pending_movies,
            "pending_total": pending_anime + pending_series + pending_movies,
        },
    }


# --- Worker state & caches ---
worker_state: Dict[str, Any] = {"state": "Idle", "current_item": ""}
library_cache: Dict[str, Any] = {"ts": 0.0, "data": None}
library_lock = Lock()


def get_cached_library(force: bool = False) -> Dict[str, Any]:
    requested_at = time.monotonic()
    with library_lock:
        updated_at = library_cache["ts"]
        if (library_cache["data"] is None or time.monotonic() - updated_at > 60
                or (force and updated_at < requested_at)):
            library_cache["data"] = build_library(probe_missing=True)
            library_cache["ts"] = time.monotonic()
        return library_cache["data"]


def enqueue_item(
    media_type: int,
    media_id: int,
    category: str,
    title: str,
    video_path: str,
    stream_index: Optional[int] = None,
) -> Optional[int]:
    with closing(get_db()) as con:
        con.execute("BEGIN IMMEDIATE")
        existing = con.execute(
            "SELECT id FROM jobs WHERE media_type = ? AND media_id = ? AND status IN ('queued','extracting','translating')",
            (media_type, media_id),
        ).fetchone()
        if existing:
            return None
        failed = con.execute(
            """SELECT id FROM jobs WHERE media_type=? AND media_id=? AND video_path=?
                      AND stream_index IS ? AND status='failed' AND extracted_path IS NOT NULL
               ORDER BY id DESC LIMIT 1""",
            (media_type, media_id, video_path, stream_index),
        ).fetchone()
        if failed:
            con.execute(
                """UPDATE jobs SET status='queued', message='Reanudación solicitada', updated_at=?,
                   retry_after=0, transient_failures=0 WHERE id=?""",
                (now_str(), failed["id"]),
            )
            con.commit()
            library_cache["ts"] = 0.0
            return failed["id"]
        cur = con.execute(
            """INSERT INTO jobs
               (media_type, media_id, category, title, video_path, stream_index, status, message, created_at, updated_at, source_backend)
               VALUES (?, ?, ?, ?, ?, ?, 'queued', 'En cola', ?, ?, 'gemini')""",
            (media_type, media_id, category, title, video_path, stream_index, now_str(), now_str()),
        )
        jid = cur.lastrowid
        con.commit()
    library_cache["ts"] = 0.0
    return jid


def update_job(job_id: int, **kwargs: Any) -> None:
    kwargs["updated_at"] = now_str()
    sets = ", ".join(f"{k} = ?" for k in kwargs)
    vals = list(kwargs.values()) + [job_id]
    with closing(get_db()) as con, con:
        con.execute(f"UPDATE jobs SET {sets} WHERE id = ?", vals)


def atomic_text(path: Path, text: str) -> None:
    with NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as file:
        temporary = Path(file.name)
        try:
            file.write(text)
            file.close()
            temporary.chmod(path.stat().st_mode & 0o777 if path.exists() else 0o644)
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)


def subtitle_digest(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def read_ass(path: Path) -> str:
    return path.read_text(encoding="utf-8-sig", errors="strict")


def prepare_ass(original: str, compact: bool = True) -> tuple[str, Dict[str, Any]]:
    lines = original.splitlines(keepends=True)
    parts_by_line = [
        line.rstrip("\r\n").split(",", 9) if line.startswith("Dialogue:") else []
        for line in lines
    ]
    clean_by_line = [
        re.sub(r"\{[^}]*\}", "", parts[9]).strip() if len(parts) == 10 else ""
        for parts in parts_by_line
    ]
    fx_counts: Dict[str, int] = {}
    eligible = [
        len(parts) == 10 and (
            not compact or (clean and not OP_ED_KARA_STYLE_RE.search(parts[3])
                            and not ASS_VECTOR_DRAW_RE.search(parts[9]))
        )
        for parts, clean in zip(parts_by_line, clean_by_line)
    ]
    for parts, clean, allowed in zip(parts_by_line, clean_by_line, eligible):
        if compact and allowed and ASS_FX_TAG_RE.search(parts[9]):
            key = clean.lower()
            fx_counts[key] = fx_counts.get(key, 0) + 1

    out: List[str] = []
    layout: List[Any] = []
    sign_indexes: Dict[str, int] = {}
    translated_count = 0
    original_count = sum(line.startswith("Dialogue:") for line in lines)
    for line, parts, clean, allowed in zip(lines, parts_by_line, clean_by_line, eligible):
        if not parts or len(parts) < 10:
            if parts:
                raise ValueError("Evento Dialogue inválido en la pista ASS")
            out.append(line)
            layout.append(line)
            continue
        if not allowed:
            layout.append(line)
            continue

        end = line[len(line.rstrip("\r\n")):]
        prefix = ",".join(parts[:9]) + ","
        key = clean.lower()
        is_sign = compact and ASS_FX_TAG_RE.search(parts[9]) and fx_counts.get(key, 0) >= 2
        if is_sign:
            tags = ASS_LEADING_TAGS_RE.match(parts[9])
            if key not in sign_indexes:
                sign_index = len(sign_indexes)
                sign_indexes[key] = translated_count
                representative = list(parts[:9])
                representative[4] = f"SUBM_SIGN_{sign_index}"
                out.append(",".join(representative) + "," + clean + (end or "\n"))
                translated_count += 1
            layout.append([sign_indexes[key], prefix, tags.group(1) if tags else "", end, True])
        else:
            layout.append([translated_count, prefix, "", end, False])
            out.append(line)
            translated_count += 1

    minimum = 40 if original_count >= 120 else max(10, int(original_count * 0.25))
    if compact and translated_count < minimum:
        if original_count >= 120 and translated_count < 5:
            raise ValueError("La pista ASS contiene menos de cinco bloques de texto traducible")
        if original_count < 120:
            return prepare_ass(original, compact=False)
    return "".join(out), {"layout": layout, "positions": translated_count, "signs": len(sign_indexes)}


def ass_positions(text: str) -> List[tuple[tuple[Any, ...], str]]:
    def timestamp(timecode: str) -> tuple[int, str, str]:
        hours, minutes, seconds = timecode.strip().split(":")
        return int(hours), minutes.zfill(2), seconds.ljust(5, "0")

    events = []
    for line in text.splitlines():
        if not line.startswith("Dialogue:"):
            continue
        parts = line.split(",", 9)
        if len(parts) != 10:
            raise ValueError("Evento Dialogue inválido en el ASS")
        layer = parts[0].split(":", 1)[1].strip().removeprefix("Marked=")
        key = (int(layer), timestamp(parts[1]), timestamp(parts[2]), parts[3].strip(), parts[4].strip())
        events.append((key, parts[9]))
    return events


def read_ass_plan(path: Path) -> Dict[str, Any]:
    return json.loads(path.read_text(encoding="utf-8"))


def save_ass_plan(path: Path, plan: Dict[str, Any]) -> None:
    atomic_text(path, json.dumps(plan, ensure_ascii=False, separators=(",", ":")))


def extract_track(video_path: str, stream_index: int, out_path: Path) -> None:
    cmd = [
        "ionice", "-c", "3", "nice", "-n", "19", "ffmpeg", "-nostdin", "-y",
        "-v", "error", "-i", video_path, "-map", f"0:{stream_index}", "-c:s", "copy", str(out_path),
    ]
    with FFMPEG_LOCK:
        res = subprocess.run(cmd, capture_output=True, text=True, timeout=180)
    if res.returncode != 0 or not out_path.exists() or out_path.stat().st_size == 0:
        raise RuntimeError(f"FFmpeg: {res.stderr.strip()[:180]}")


def prepare_job_source(
    sub_path: Path, plan_path: Path, video_path: str, stream_index: Optional[int], extracted_by_us: bool
) -> None:
    is_ass = sub_path.suffix.lower() in (".ass", ".ssa")
    if is_ass and plan_path.exists():
        plan = read_ass_plan(plan_path)
        if sub_path.exists() and subtitle_digest(read_ass(sub_path)) == plan["source_sha"]:
            return
    if not is_ass:
        if not sub_path.exists() and extracted_by_us:
            with TemporaryDirectory(dir=sub_path.parent) as tempdir:
                output = Path(tempdir) / sub_path.name
                extract_track(video_path, stream_index, output)
                output.replace(sub_path)
        return
    if extracted_by_us:
        if stream_index is None:
            raise ValueError("Falta el índice de la pista ASS original")
        with TemporaryDirectory(dir=DATA_DIR) as tempdir:
            output = Path(tempdir) / "original.ass"
            extract_track(video_path, stream_index, output)
            compact, plan = prepare_ass(read_ass(output))
        if sub_path.exists() and read_ass(sub_path) != compact:
            raise ValueError("El ASS de origen cambió. Se conservó para evitar mezclar traducciones")
    else:
        compact, plan = prepare_ass(read_ass(sub_path), compact=False)
    plan["source_sha"] = subtitle_digest(compact)
    save_ass_plan(plan_path, plan)
    if not sub_path.exists():
        atomic_text(sub_path, compact)


def finalize_ass(sub_path: Path, target_path: Path, plan_path: Path) -> tuple[int, int]:
    plan = read_ass_plan(plan_path)
    translated_text = read_ass(target_path)
    if subtitle_digest(translated_text) == plan.get("target_sha"):
        return plan["final_events"], plan["signs"]

    source_text = read_ass(sub_path)
    if subtitle_digest(source_text) != plan["source_sha"]:
        raise ValueError("El ASS de origen cambió durante la traducción")
    source_events = ass_positions(source_text)
    translated_events = ass_positions(translated_text)
    translations: Dict[Any, Any] = defaultdict(deque)
    for key, value in translated_events:
        translations[key].append(value)
    if len(source_events) != plan["positions"] or len(translated_events) != plan["positions"]:
        raise ValueError(f"ASS incompleto: {len(translated_events)}/{plan['positions']} posiciones")

    values = []
    for key, source_value in source_events:
        if not translations[key]:
            raise ValueError(f"Falta una posición ASS en {key[1]}")
        value = translations[key].popleft()
        if source_value.strip() and not value.strip():
            raise ValueError(f"Hay una traducción vacía en {key[1]}")
        values.append(value)

    restored = []
    for entry in plan["layout"]:
        if isinstance(entry, str):
            restored.append(entry)
            continue
        index, prefix, tags, end, is_sign = entry
        value = STRAY_ARTIFACT_RE.sub(r"\1", values[index])
        if is_sign:
            value = re.sub(r"\{[^}]*\}", "", value).strip()
            if not value:
                raise ValueError("Hay un cartel animado sin traducción")
        restored.append(prefix + tags + value + end)
    final = "".join(restored)
    plan["final_events"] = len(ass_positions(final))
    plan["target_sha"] = subtitle_digest(final)
    save_ass_plan(plan_path, plan)
    atomic_text(target_path, final)
    return plan["final_events"], plan["signs"]


def build_target_path(source: Path, source_lang: str, target_lang: str) -> Path:
    stem = source.stem
    suffix = f".{source_lang}"
    if stem.lower().endswith(suffix.lower()):
        base = stem[: -len(suffix)]
    else:
        for marker in (".en-us", ".en-gb", ".eng", ".en", ".pt-br", ".por", ".pt", ".fre", ".fra", ".fr", ".ita", ".it", ".jpn", ".ja", ".ger", ".deu", ".de"):
            if stem.lower().endswith(marker):
                base = stem[: -len(marker)]
                break
        else:
            base = stem
    return source.with_name(f"{base}.{target_lang}{source.suffix}")


def defer_temporary_failure(job_id: int, reason: str) -> None:
    with closing(get_db()) as con, con:
        job = con.execute("SELECT status, transient_failures FROM jobs WHERE id = ?", (job_id,)).fetchone()
        if not job or job["status"] == "done":
            return
        failures = job["transient_failures"]
        if failures < len(TRANSIENT_RETRY_DELAYS):
            delay = TRANSIENT_RETRY_DELAYS[failures]
            status = "queued"
            message = f"{reason} · reintento {failures + 1}/{len(TRANSIENT_RETRY_DELAYS)} en {delay} s"
        else:
            delay = 0
            status = "failed"
            message = f"{reason} · se agotaron los reintentos temporales"
        con.execute(
            """UPDATE jobs SET status=?, message=?, updated_at=?, retry_after=?,
               transient_failures=? WHERE id=?""",
            (status, message[:220], now_str(), int(time.time()) + delay if delay else 0, failures + 1, job_id),
        )


def pause_for_quota(job_id: int, exc: GeminiQuotaError) -> None:
    if exc.is_daily:
        until = (
            datetime.now() + timedelta(seconds=exc.retry_after + 5)
            if exc.retry_after is not None
            else next_gemini_quota_reset()
        )
    else:
        until = datetime.now() + timedelta(seconds=(exc.retry_after + 5) if exc.retry_after is not None else 65)
    reason = str(exc)
    with closing(get_db()) as con, con:
        con.executemany(
            "INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)",
            [("paused_until", until.isoformat(timespec="seconds")), ("pause_reason", reason)],
        )
        con.execute(
            "UPDATE jobs SET status='queued', message=?, updated_at=?, retry_after=0 WHERE id=?",
            (f"{reason} · reanuda {until.strftime('%H:%M')}", now_str(), job_id),
        )


def queued_job() -> Optional[Dict[str, Any]]:
    with closing(get_db()) as con:
        row = con.execute(
            "SELECT * FROM jobs WHERE status='queued' AND retry_after <= ? ORDER BY id LIMIT 1",
            (int(time.time()),),
        ).fetchone()
    return dict(row) if row else None


def ass_completed_message(blocks: int, signs: int) -> str:
    message = f"Listo (ASS · {blocks} bloques traducidos"
    if signs:
        message += f" · {signs} carteles restaurados"
    return message + ")"


def mark_job_done(
    job_id: int,
    media_type: int,
    target_path: str,
    target_lines: int,
    message: str,
    result: Dict[str, Any],
    duration_sec: float,
) -> None:
    today = today_str()
    lines = int(result.get("total_lines", 0))
    chars = int(result.get("chars_translated", 0))
    api_calls = int(result.get("api_calls", 0))
    retries = int(result.get("retries", 0))
    batches = int(result.get("batches", 0))
    model = str(result.get("model", ""))
    is_movie = 1 if media_type == 1 else 0
    is_ep = 1 if media_type == 3 else 0

    with closing(get_db()) as con, con:
        updated = con.execute(
            """UPDATE jobs SET status='done', target_path=?, target_lines=?, message=?,
                 updated_at=?, retry_after=0, transient_failures=0, model=?,
                 chars_translated=?, duration_sec=?, batches=?, retries=?, source_backend='gemini'
               WHERE id=? AND status<>'done'""",
            (target_path, target_lines, message, now_str(), model, chars, round(duration_sec, 1), batches, retries, job_id),
        )
        if updated.rowcount:
            con.execute(
                """INSERT INTO daily_stats (day, count) VALUES (?, 1)
                   ON CONFLICT(day) DO UPDATE SET count = count + 1""",
                (today,),
            )
            con.execute(
                """INSERT INTO stats_daily (day, files, lines, chars, movies, episodes, api_calls, retries)
                   VALUES (?, 1, ?, ?, ?, ?, ?, ?)
                   ON CONFLICT(day) DO UPDATE SET
                     files = files + 1,
                     lines = lines + excluded.lines,
                     chars = chars + excluded.chars,
                     movies = movies + excluded.movies,
                     episodes = episodes + excluded.episodes,
                     api_calls = api_calls + excluded.api_calls,
                     retries = retries + excluded.retries""",
                (today, lines, chars, is_movie, is_ep, api_calls, retries),
            )


async def process_one_job(job: Dict[str, Any]) -> None:
    jid = job["id"]
    vpath = job["video_path"]
    plan_path = DATA_DIR / f"ass-job-{jid}.json"
    started = time.monotonic()
    try:
        cfg = get_translator_config()
        if not cfg["api_key"]:
            update_job(jid, status="failed", message="Falta API key de Gemini en Configuración")
            return

        worker_state.update(state="Extrayendo", current_item=job["title"])
        update_job(jid, status="extracting", message="Preparando subtítulo de origen…")

        sub_path = job["extracted_path"]
        extracted_by_us = bool(job["extracted_by_us"])
        source_lang = job["source_language"] or "en"
        stream_index = job["stream_index"]

        if not sub_path:
            external = find_external_subs(vpath)
            if external["es"]:
                update_job(jid, status="done", message="Ya tenía subtítulo en idioma destino")
                return
            sub_path = external["en"]
            if not sub_path:
                probe = await asyncio.to_thread(probe_video_tracks, vpath)
                if stream_index is None:
                    stream_index = probe["best_en_index"]
                chosen = next((track for track in probe["tracks"] if track["index"] == stream_index), None)
                if not chosen:
                    raise ValueError("No se encontró pista de diálogo válida")
                source_lang = track_source_language(chosen)
                extension = "ass" if chosen["codec"] in ("ass", "ssa") else "srt"
                video = Path(vpath)
                sub_path = str(video.with_name(f"{video.stem}.{source_lang}.{extension}"))
                extracted_by_us = True
            update_job(
                jid, extracted_path=sub_path, extracted_by_us=int(extracted_by_us),
                source_language=source_lang, stream_index=stream_index,
            )

        source = Path(sub_path)
        is_ass = source.suffix.lower() in (".ass", ".ssa")
        await asyncio.to_thread(prepare_job_source, source, plan_path, vpath, stream_index, extracted_by_us)
        src_lines = count_subtitle_lines(sub_path)
        if src_lines < 5:
            raise ValueError(f"Pista de origen demasiado corta ({src_lines} eventos)")

        target = build_target_path(source, source_lang, cfg["target_lang"])
        update_job(
            jid, status="translating", source_lines=src_lines, model=cfg["model"],
            message=f"Traduciendo {src_lines} bloques a {cfg['target_lang']}…",
        )
        worker_state.update(state="Traduciendo", current_item=f"{job['title']} (0/{src_lines})")

        last_db_progress = {"done": -1}

        def on_progress(done: int, total: int) -> None:
            pct = int((done / total) * 100) if total else 0
            worker_state["current_item"] = f"{job['title']} ({done}/{total} · {pct}%)"
            # Avoid excessive SQLite writes: update DB on meaningful jumps
            if done == total or done - last_db_progress["done"] >= 20 or last_db_progress["done"] == -1:
                last_db_progress["done"] = done
                update_job(jid, message=f"Traduciendo {done}/{total} bloques ({pct}%) · {cfg['model']}")

        result = await translate_subtitle_file(
            source_path=source,
            target_path=target,
            source_lang=source_lang,
            cfg=cfg,
            data_dir=DATA_DIR,
            job_id=jid,
            on_progress=on_progress,
        )

        if is_ass:
            target_lines, signs = await asyncio.to_thread(finalize_ass, source, target, plan_path)
            message = ass_completed_message(src_lines, signs)
        else:
            target_lines = count_subtitle_lines(str(target))
            if target_lines != src_lines:
                raise ValueError(f"Subtítulo incompleto ({target_lines}/{src_lines} eventos)")
            clean_subtitle_artifacts(str(target))
            message = f"Listo ({target_lines}/{src_lines} eventos)"

        duration = time.monotonic() - started
        mark_job_done(jid, job["media_type"], str(target), target_lines, message, result, duration)
        if extracted_by_us and get_setting("delete_source_after", "true") == "true":
            source.unlink(missing_ok=True)
        plan_path.unlink(missing_ok=True)
    except GeminiQuotaError as exc:
        pause_for_quota(jid, exc)
    except GeminiTemporaryError as exc:
        defer_temporary_failure(jid, str(exc))
    except (GeminiBatchFormatError, GeminiError) as exc:
        update_job(jid, status="failed", message=str(exc)[:220])
    except sqlite3.OperationalError as exc:
        if re.search(r"locked|busy|unable to open database", str(exc), re.I):
            defer_temporary_failure(jid, "Base de datos temporalmente ocupada")
        else:
            update_job(jid, status="failed", message=str(exc)[:220])
    except Exception as exc:
        with closing(get_db()) as con:
            state = con.execute("SELECT status FROM jobs WHERE id = ?", (jid,)).fetchone()
        if state and state["status"] != "done":
            update_job(jid, status="failed", message=str(exc)[:220])
    finally:
        worker_state.update(state="Idle", current_item="")
        library_cache["ts"] = 0.0


async def queue_worker_loop() -> None:
    while True:
        try:
            pinfo = get_pause_info()
            if pinfo["paused"]:
                worker_state["state"] = "Pausado (cuota)"
                worker_state["current_item"] = f"Reanuda en {pinfo['resume_in']} ({pinfo['paused_until'][-5:]})"
                await asyncio.sleep(10)
                continue
            job = queued_job()
            if not job:
                worker_state.update(state="Idle", current_item="")
                await asyncio.sleep(3)
                continue
            daily_limit = int(get_setting("daily_limit", "40"))
            if get_translated_today() >= daily_limit:
                worker_state.update(
                    state="En espera (límite diario)",
                    current_item="Pendientes conservados hasta el siguiente día",
                )
                await asyncio.sleep(20)
                continue
            await process_one_job(job)
        except Exception:
            logger.exception("Error en el worker de SubManager")
            await asyncio.sleep(5)


async def auto_scheduler_loop() -> None:
    await asyncio.sleep(20)
    while True:
        try:
            if get_setting("auto_mode", "false") == "true" and get_setting("gemini_api_key"):
                daily_limit = int(get_setting("daily_limit", "40"))
                remaining = daily_limit - get_translated_today()
                if remaining > 0:
                    lib = await asyncio.to_thread(get_cached_library, True)
                    added = 0
                    for cat_key in ("anime", "series"):
                        for sh in lib[cat_key]:
                            for se in sh["seasons"]:
                                for ep in se["episodes"]:
                                    if added >= remaining:
                                        break
                                    if ep["status"] == "missing" and ep["video_path"]:
                                        jid = enqueue_item(
                                            3, ep["id"], cat_key,
                                            f"{sh['title']} S{se['season_number']:02d}E{ep['episode_number']:02d}",
                                            ep["video_path"], ep["best_en_index"],
                                        )
                                        if jid:
                                            added += 1
                    for mv in lib["movies"]:
                        if added >= remaining:
                            break
                        if mv["status"] == "missing" and mv["video_path"]:
                            jid = enqueue_item(1, mv["id"], "movies", mv["title"], mv["video_path"], mv["best_en_index"])
                            if jid:
                                added += 1
        except Exception:
            logger.exception("Error en auto_scheduler_loop")
        await asyncio.sleep(1800)


@app.on_event("startup")
async def on_startup() -> None:
    init_db()
    with closing(get_db()) as con, con:
        con.execute(
            "UPDATE jobs SET status = 'queued', message = 'Reencolado tras reinicio' WHERE status IN ('extracting','translating')"
        )
    asyncio.create_task(queue_worker_loop())
    asyncio.create_task(auto_scheduler_loop())


# --- API Models & Routes ---
class ModeBody(BaseModel):
    auto_mode: bool


class SettingsUpdateBody(BaseModel):
    auto_mode: Optional[bool] = None
    daily_limit: Optional[int] = None
    delete_source_after: Optional[bool] = None
    target_lang: Optional[str] = None
    media_root: Optional[str] = None
    anime_path_keywords: Optional[str] = None
    # Gemini
    gemini_api_key: Optional[str] = None
    clear_gemini_api_key: Optional[bool] = False
    gemini_model: Optional[str] = None
    max_batch_size: Optional[int] = None
    ai_context_before: Optional[int] = None
    ai_context_after: Optional[int] = None
    ai_context_use_translated: Optional[bool] = None
    ai_temperature: Optional[float] = None
    ai_prompt: Optional[str] = None
    preserve_line_breaks: Optional[bool] = None
    max_retries: Optional[int] = None
    retry_delay: Optional[int] = None
    retry_delay_multiplier: Optional[int] = None
    request_timeout: Optional[int] = None
    # Catalog
    catalog_backend: Optional[str] = None
    sonarr_url: Optional[str] = None
    sonarr_api_key: Optional[str] = None
    clear_sonarr_api_key: Optional[bool] = False
    sonarr_path_from: Optional[str] = None
    radarr_url: Optional[str] = None
    radarr_api_key: Optional[str] = None
    clear_radarr_api_key: Optional[bool] = False
    radarr_path_from: Optional[str] = None


class TestConnectionBody(BaseModel):
    url: Optional[str] = None
    api_key: Optional[str] = None
    model: Optional[str] = None


class EpisodeTranslateBody(BaseModel):
    stream_index: Optional[int] = Field(default=None, ge=0)


def requested_track(media: Dict[str, Any], body: Optional[EpisodeTranslateBody]) -> Optional[int]:
    if not body or body.stream_index is None or media["has_external_en"]:
        return media["best_en_index"]
    if any(track["index"] == body.stream_index for track in media["tracks"]):
        return body.stream_index
    raise HTTPException(422, "La pista seleccionada ya no está disponible")


@app.get("/health")
def health() -> Dict[str, bool]:
    with closing(get_db()) as con:
        con.execute("SELECT 1 FROM settings LIMIT 1").fetchone()
    return {"ok": True}


@app.get("/api/status")
async def api_status() -> Dict[str, Any]:
    lib = await asyncio.to_thread(get_cached_library, False)
    with closing(get_db()) as con:
        q_size = con.execute(
            "SELECT COUNT(*) AS c FROM jobs WHERE status IN ('queued','extracting','translating')"
        ).fetchone()["c"]
    pinfo = get_pause_info()
    return {
        "auto_mode": get_setting("auto_mode", "false") == "true",
        "delete_source_after": get_setting("delete_source_after", "true") == "true",
        "daily_limit": int(get_setting("daily_limit", "40")),
        "translated_today": get_translated_today(),
        "state": worker_state["state"],
        "current_item": worker_state["current_item"],
        "queue_size": q_size,
        "model": get_setting("gemini_model", "gemini-3.5-flash-lite"),
        "target_lang": get_setting("target_lang", "es-MX"),
        "gemini_configured": bool(get_setting("gemini_api_key")),
        "sources": lib.get("sources", {}),
        "catalog_errors": lib.get("catalog_errors", []),
        **pinfo,
        **lib["counts"],
    }


@app.get("/api/settings")
def api_get_settings() -> Dict[str, Any]:
    return get_all_settings_public()


@app.post("/api/settings")
def api_save_settings(body: SettingsUpdateBody) -> Dict[str, Any]:
    updates: Dict[str, Any] = {}
    data = body.model_dump(exclude_none=True)
    catalog_changed = False

    for key, val in data.items():
        if key.startswith("clear_"):
            continue
        if key in SECRET_KEYS:
            # Never overwrite an existing key with an empty string unless clear_* is explicitly true
            if str(val).strip():
                updates[key] = str(val).strip()
                if key in ("sonarr_api_key", "radarr_api_key"):
                    catalog_changed = True
            continue
        if key in ("catalog_backend", "sonarr_url", "sonarr_path_from", "radarr_url", "radarr_path_from", "media_root", "anime_path_keywords", "target_lang"):
            catalog_changed = True
        updates[key] = val

    if body.clear_gemini_api_key:
        updates["gemini_api_key"] = ""
    if body.clear_sonarr_api_key:
        updates["sonarr_api_key"] = ""
        catalog_changed = True
    if body.clear_radarr_api_key:
        updates["radarr_api_key"] = ""
        catalog_changed = True

    if updates:
        set_settings_bulk(updates)
    if catalog_changed:
        library_cache["ts"] = 0.0
    return {"ok": True, "settings": get_all_settings_public()}


@app.post("/api/settings/test/gemini")
async def api_test_gemini(body: TestConnectionBody) -> Dict[str, Any]:
    api_key = (body.api_key or "").strip() or get_setting("gemini_api_key")
    model = (body.model or "").strip() or get_setting("gemini_model", "gemini-3.5-flash-lite")
    try:
        return await test_gemini_connection(api_key, model)
    except Exception as exc:
        raise HTTPException(400, str(exc)[:200])


@app.post("/api/settings/test/sonarr")
async def api_test_sonarr(body: TestConnectionBody) -> Dict[str, Any]:
    url = (body.url or "").strip() or get_setting("sonarr_url")
    api_key = (body.api_key or "").strip() or get_setting("sonarr_api_key")
    try:
        return await asyncio.to_thread(test_arr_connection, "sonarr", url, api_key)
    except Exception as exc:
        raise HTTPException(400, str(exc)[:200])


@app.post("/api/settings/test/radarr")
async def api_test_radarr(body: TestConnectionBody) -> Dict[str, Any]:
    url = (body.url or "").strip() or get_setting("radarr_url")
    api_key = (body.api_key or "").strip() or get_setting("radarr_api_key")
    try:
        return await asyncio.to_thread(test_arr_connection, "radarr", url, api_key)
    except Exception as exc:
        raise HTTPException(400, str(exc)[:200])


@app.get("/api/stats")
def api_stats(days: int = 30) -> Dict[str, Any]:
    days = max(7, min(90, days))
    start_day = (datetime.now() - timedelta(days=days - 1)).strftime("%Y-%m-%d")
    with closing(get_db()) as con:
        rows = con.execute(
            """SELECT day, files, lines, chars, movies, episodes, api_calls, retries
               FROM stats_daily WHERE day >= ? ORDER BY day""",
            (start_day,),
        ).fetchall()
        totals = con.execute(
            """SELECT COALESCE(SUM(files), 0) AS files,
                      COALESCE(SUM(lines), 0) AS lines,
                      COALESCE(SUM(chars), 0) AS chars,
                      COALESCE(SUM(movies), 0) AS movies,
                      COALESCE(SUM(episodes), 0) AS episodes,
                      COALESCE(SUM(api_calls), 0) AS api_calls,
                      COALESCE(SUM(retries), 0) AS retries
               FROM stats_daily"""
        ).fetchone()
        by_cat = con.execute(
            """SELECT category, COUNT(*) AS c FROM jobs WHERE status='done' GROUP BY category"""
        ).fetchall()
        by_model = con.execute(
            """SELECT COALESCE(NULLIF(model, ''), 'legacy') AS m, COUNT(*) AS c
               FROM jobs WHERE status='done' GROUP BY m ORDER BY c DESC"""
        ).fetchall()

    by_day = {r["day"]: dict(r) for r in rows}
    series = []
    for i in range(days):
        d = (datetime.now() - timedelta(days=days - 1 - i)).strftime("%Y-%m-%d")
        row = by_day.get(d)
        series.append(
            {
                "day": d,
                "files": row["files"] if row else 0,
                "lines": row["lines"] if row else 0,
                "chars": row["chars"] if row else 0,
                "api_calls": row["api_calls"] if row else 0,
                "retries": row["retries"] if row else 0,
            }
        )

    return {
        "totals": dict(totals) if totals else {},
        "today": get_translated_today(),
        "by_category": {r["category"]: r["c"] for r in by_cat},
        "by_model": [{"model": r["m"], "count": r["c"]} for r in by_model],
        "series": series,
        "days": days,
    }


@app.post("/api/queue/resume")
async def api_resume_queue() -> Dict[str, Any]:
    set_setting("paused_until", "")
    set_setting("pause_reason", "")
    worker_state["state"] = "Idle"
    worker_state["current_item"] = ""
    return {"ok": True, "paused": False}


@app.get("/api/library")
async def api_library(force: bool = False) -> Dict[str, Any]:
    return await asyncio.to_thread(get_cached_library, force)


@app.post("/api/rescan")
async def api_rescan() -> Dict[str, Any]:
    lib = await asyncio.to_thread(get_cached_library, True)
    return {"ok": True, "counts": lib["counts"], "sources": lib["sources"], "catalog_errors": lib["catalog_errors"]}


@app.post("/api/mode")
async def api_set_mode(body: ModeBody) -> Dict[str, Any]:
    set_setting("auto_mode", "true" if body.auto_mode else "false")
    return {"ok": True, "auto_mode": body.auto_mode}


@app.post("/api/translate/episode/{episode_id}")
async def api_translate_episode(episode_id: int, body: Optional[EpisodeTranslateBody] = None) -> Dict[str, Any]:
    lib = await asyncio.to_thread(get_cached_library, False)
    for cat in ("anime", "series"):
        for sh in lib[cat]:
            for se in sh["seasons"]:
                for ep in se["episodes"]:
                    if ep["id"] == episode_id:
                        if not ep["video_path"]:
                            raise HTTPException(404, "Archivo de video no encontrado")
                        s_idx = requested_track(ep, body)
                        jid = enqueue_item(
                            3, ep["id"], cat,
                            f"{sh['title']} S{se['season_number']:02d}E{ep['episode_number']:02d}",
                            ep["video_path"], s_idx,
                        )
                        return {"ok": True, "job_id": jid, "already_queued": jid is None}
    raise HTTPException(404, "Episodio no encontrado")


@app.post("/api/translate/season/{show_id}/{season_number}")
async def api_translate_season(show_id: int, season_number: int) -> Dict[str, Any]:
    lib = await asyncio.to_thread(get_cached_library, False)
    added = 0
    for cat in ("anime", "series"):
        for sh in lib[cat]:
            if sh["id"] == show_id:
                for se in sh["seasons"]:
                    if se["season_number"] == season_number:
                        for ep in se["episodes"]:
                            if ep["status"] == "missing" and ep["video_path"]:
                                jid = enqueue_item(
                                    3, ep["id"], cat,
                                    f"{sh['title']} S{se['season_number']:02d}E{ep['episode_number']:02d}",
                                    ep["video_path"], ep["best_en_index"],
                                )
                                if jid:
                                    added += 1
                        return {"ok": True, "queued": added}
    raise HTTPException(404, "Temporada no encontrada")


@app.post("/api/translate/show/{show_id}")
async def api_translate_show(show_id: int) -> Dict[str, Any]:
    lib = await asyncio.to_thread(get_cached_library, False)
    added = 0
    for cat in ("anime", "series"):
        for sh in lib[cat]:
            if sh["id"] == show_id:
                for se in sh["seasons"]:
                    for ep in se["episodes"]:
                        if ep["status"] == "missing" and ep["video_path"]:
                            jid = enqueue_item(
                                3, ep["id"], cat,
                                f"{sh['title']} S{se['season_number']:02d}E{ep['episode_number']:02d}",
                                ep["video_path"], ep["best_en_index"],
                            )
                            if jid:
                                added += 1
                return {"ok": True, "queued": added}
    raise HTTPException(404, "Serie no encontrada")


@app.post("/api/translate/movie/{movie_id}")
async def api_translate_movie(movie_id: int, body: Optional[EpisodeTranslateBody] = None) -> Dict[str, Any]:
    lib = await asyncio.to_thread(get_cached_library, False)
    for mv in lib["movies"]:
        if mv["id"] == movie_id:
            if not mv["video_path"]:
                raise HTTPException(404, "Archivo de video no encontrado")
            s_idx = requested_track(mv, body)
            jid = enqueue_item(1, mv["id"], "movies", mv["title"], mv["video_path"], s_idx)
            return {"ok": True, "job_id": jid, "already_queued": jid is None}
    raise HTTPException(404, "Película no encontrada")


@app.get("/api/jobs")
async def api_jobs(limit: int = 50) -> List[Dict[str, Any]]:
    with closing(get_db()) as con:
        rows = con.execute("SELECT * FROM jobs ORDER BY id DESC LIMIT ?", (max(1, min(200, limit)),)).fetchall()
    out = []
    for row in rows:
        j = dict(row)
        j["has_checkpoint"] = (DATA_DIR / f"ckpt-job-{j['id']}.json").exists()
        out.append(j)
    return out


@app.post("/api/jobs/{job_id}/retry")
async def api_retry_job(job_id: int) -> Dict[str, Any]:
    with closing(get_db()) as con, con:
        row = con.execute("SELECT id, status FROM jobs WHERE id = ?", (job_id,)).fetchone()
        if not row:
            raise HTTPException(404, "Trabajo no encontrado")
        if row["status"] in ("queued", "extracting", "translating"):
            return {"ok": True, "already_queued": True}
        con.execute(
            """UPDATE jobs SET status='queued', message='Reintento manual solicitado',
               updated_at=?, retry_after=0, transient_failures=0 WHERE id=?""",
            (now_str(), job_id),
        )
    library_cache["ts"] = 0.0
    return {"ok": True}


@app.post("/api/queue/clear")
async def api_clear_queue() -> Dict[str, Any]:
    with closing(get_db()) as con, con:
        cur = con.execute(
            "DELETE FROM jobs WHERE status='queued' AND extracted_path IS NULL"
        )
        retained = con.execute("SELECT COUNT(*) FROM jobs WHERE status='queued'").fetchone()[0]
    library_cache["ts"] = 0.0
    return {"ok": True, "cleared": cur.rowcount, "retained": retained}


static_dir = Path(__file__).parent / "static"
app.mount("/static", StaticFiles(directory=static_dir), name="static")


@app.get("/")
async def index() -> FileResponse:
    return FileResponse(static_dir / "index.html")
