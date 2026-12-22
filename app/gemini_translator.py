import asyncio
import hashlib
import json
import logging
import re
from pathlib import Path
from tempfile import NamedTemporaryFile
from typing import Any, Callable, Dict, List, Optional, Tuple

import httpx

logger = logging.getLogger("uvicorn.error")

GEMINI_API_BASE = "https://generativelanguage.googleapis.com/v1beta/models"

ASS_TAG_RE = re.compile(r"\{[^}]*\}")
ASS_BREAK_RE = re.compile(r"\\[Nnh]")
PLACEHOLDER_RE = re.compile(r"⟦(?:T\d+|NL|nl|SP)⟧")
TAG_TOKEN_RE = re.compile(r"⟦T\d+⟧")
BREAK_TOKEN_RE = re.compile(r"⟦NL⟧")
LEADING_ASS_TAGS_RE = re.compile(r"^((?:\{[^}]*\})+)")

RETRYABLE_HTTP = {408, 425, 429, 500, 502, 503, 504}


class GeminiError(RuntimeError):
    pass


class GeminiQuotaError(GeminiError):
    def __init__(self, message: str, is_daily: bool, retry_after: Optional[float] = None):
        super().__init__(message)
        self.is_daily = is_daily
        self.retry_after = retry_after


class GeminiTemporaryError(GeminiError):
    pass


class GeminiBatchFormatError(GeminiError):
    pass


def _atomic_write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as tmp:
        tmp_path = Path(tmp.name)
        try:
            tmp.write(text)
            tmp.close()
            tmp_path.chmod(0o644)
            tmp_path.replace(path)
        finally:
            tmp_path.unlink(missing_ok=True)


def _sha256(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


# --- Subtitle Parsing & Reconstruction (ASS / SRT / VTT) ---

def parse_subtitle_file(path: Path) -> Dict[str, Any]:
    raw = path.read_text(encoding="utf-8-sig", errors="strict")
    ext = path.suffix.lower()
    if ext in (".ass", ".ssa"):
        return _parse_ass(raw, ext)
    if ext in (".srt", ".vtt"):
        return _parse_srt_vtt(raw, ext)
    raise ValueError(f"Formato de subtítulo no soportado: {ext}")


def _parse_ass(raw: str, ext: str) -> Dict[str, Any]:
    lines = raw.splitlines(keepends=True)
    entries: List[Dict[str, Any]] = []
    template: List[Any] = []
    for line in lines:
        if line.startswith("Dialogue:"):
            stripped = line.rstrip("\r\n")
            ending = line[len(stripped):]
            parts = stripped.split(",", 9)
            if len(parts) != 10:
                raise ValueError("Evento Dialogue inválido en ASS")
            prefix = ",".join(parts[:9]) + ","
            body = parts[9]
            idx = len(entries)
            entries.append({"id": idx, "text": body})
            template.append(("event", idx, prefix, ending))
        else:
            template.append(("raw", line))
    return {"format": "ass", "ext": ext, "entries": entries, "template": template, "raw_sha": _sha256(raw)}


def _parse_srt_vtt(raw: str, ext: str) -> Dict[str, Any]:
    # Normalize line endings cleanly while remembering original newline style
    newline = "\r\n" if "\r\n" in raw else "\n"
    blocks = re.split(r"(?:\r?\n){2,}", raw.strip("\r\n"))
    entries: List[Dict[str, Any]] = []
    template: List[Any] = []
    for block in blocks:
        lines = block.splitlines()
        ts_idx = next((i for i, ln in enumerate(lines) if "-->" in ln), None)
        if ts_idx is None:
            template.append(("raw", block))
            continue
        header_lines = lines[: ts_idx + 1]
        text_lines = lines[ts_idx + 1:]
        body = "\n".join(text_lines)
        idx = len(entries)
        entries.append({"id": idx, "text": body})
        template.append(("event", idx, header_lines))
    return {
        "format": "srt",
        "ext": ext,
        "newline": newline,
        "entries": entries,
        "template": template,
        "raw_sha": _sha256(raw),
    }


def render_subtitle(parsed: Dict[str, Any], translations: Dict[int, str]) -> str:
    if parsed["format"] == "ass":
        out: List[str] = []
        for item in parsed["template"]:
            if item[0] == "raw":
                out.append(item[1])
            else:
                _, idx, prefix, ending = item
                text = translations[idx].replace("\r", "").replace("\n", r"\N")
                out.append(prefix + text + ending)
        return "".join(out)

    nl = parsed.get("newline", "\n")
    out_blocks: List[str] = []
    for item in parsed["template"]:
        if item[0] == "raw":
            out_blocks.append(item[1])
        else:
            _, idx, header_lines = item
            body = translations[idx].replace("\r\n", "\n").replace("\r", "\n")
            out_blocks.append(nl.join(header_lines + body.split("\n")))
    return (nl + nl).join(out_blocks) + nl


# --- Tag & Line-Break Masking ---

def mask_text(text: str, is_ass: bool, preserve_line_breaks: bool) -> Tuple[str, Dict[str, str]]:
    mapping: Dict[str, str] = {}
    counter = 0

    def repl_tag(match: re.Match[str]) -> str:
        nonlocal counter
        token = f"⟦T{counter}⟧"
        mapping[token] = match.group(0)
        counter += 1
        return token

    masked = text
    if is_ass:
        masked = ASS_TAG_RE.sub(repl_tag, masked)
        if preserve_line_breaks:
            masked = masked.replace(r"\N", "⟦NL⟧").replace(r"\n", "⟦nl⟧").replace(r"\h", "⟦SP⟧")
        else:
            masked = masked.replace(r"\N", " ").replace(r"\n", " ").replace(r"\h", " ")
    else:
        if preserve_line_breaks:
            masked = masked.replace("\r\n", "\n").replace("\n", "⟦NL⟧")
        else:
            masked = re.sub(r"\r?\n", " ", masked)
    return masked, mapping


def unmask_text(
    original: str,
    translated: str,
    mapping: Dict[str, str],
    is_ass: bool,
    preserve_line_breaks: bool,
    strict_tags: bool = True,
) -> str:
    out = (translated or "").strip()
    if original.strip() and not out:
        raise GeminiBatchFormatError("Traducción vacía devuelta por Gemini")

    if is_ass:
        # Validate every override tag token survived
        missing_tags = [tok for tok in mapping if tok not in out]
        if missing_tags:
            if strict_tags:
                raise GeminiBatchFormatError(f"Gemini omitió tags ASS: {', '.join(missing_tags[:3])}")
            # Last-resort fallback for batch_size=1: preserve leading ASS tags, strip orphan tokens
            leading = LEADING_ASS_TAGS_RE.match(original)
            prefix = leading.group(1) if leading else ""
            cleaned = PLACEHOLDER_RE.sub("", out).strip()
            if not cleaned:
                raise GeminiBatchFormatError("Traducción vacía tras limpiar tokens ASS")
            if preserve_line_breaks and r"\N" in original and r"\N" not in cleaned:
                logger.warning("Line break count mismatch in ASS line; collapsing to single line.")
            out = prefix + cleaned
            return out

        for tok, orig_tag in mapping.items():
            out = out.replace(tok, orig_tag)

        # Remove any hallucinated stray tokens
        out = PLACEHOLDER_RE.sub(
            lambda m: {
                "⟦NL⟧": r"\N" if preserve_line_breaks else " ",
                "⟦nl⟧": r"\n" if preserve_line_breaks else " ",
                "⟦SP⟧": r"\h" if preserve_line_breaks else " ",
            }.get(m.group(0), ""),
            out,
        )
        # If source had no \N or model dropped \N, handle gracefully like Lingarr
        src_nl = original.count(r"\N")
        out_nl = out.count(r"\N")
        if preserve_line_breaks and src_nl > 0 and out_nl != src_nl:
            logger.warning("ASS line break mismatch (expected %d, got %d); keeping model output.", src_nl, out_nl)
        return out

    # SRT / VTT
    src_nl = original.replace("\r\n", "\n").count("\n")
    out_nl = out.count("⟦NL⟧")
    if preserve_line_breaks and src_nl > 0 and out_nl != src_nl:
        # Match Lingarr's proven behavior: collapse to single line rather than failing the whole file
        logger.warning("SRT line break mismatch (expected %d, got %d); collapsing to single line.", src_nl, out_nl)
        out = out.replace("⟦NL⟧", " ").replace("⟦nl⟧", " ").replace("⟦SP⟧", " ")
        out = re.sub(r"\s{2,}", " ", out).strip()
    else:
        out = out.replace("⟦NL⟧", "\n").replace("⟦nl⟧", "\n").replace("⟦SP⟧", " ")
    out = TAG_TOKEN_RE.sub("", out)
    return out.strip()


# --- Checkpointing ---

def _checkpoint_path(data_dir: Path, job_id: int) -> Path:
    return data_dir / f"ckpt-job-{job_id}.json"


def load_checkpoint(data_dir: Path, job_id: int, source_sha: str) -> Dict[int, str]:
    p = _checkpoint_path(data_dir, job_id)
    if not p.exists():
        return {}
    try:
        data = json.loads(p.read_text(encoding="utf-8"))
        if data.get("source_sha") != source_sha:
            return {}
        return {int(k): str(v) for k, v in data.get("translations", {}).items()}
    except (OSError, ValueError, TypeError, AttributeError):
        return {}


def save_checkpoint(data_dir: Path, job_id: int, source_sha: str, translations: Dict[int, str]) -> None:
    payload = {
        "source_sha": source_sha,
        "translations": {str(k): v for k, v in translations.items()},
    }
    _atomic_write(
        _checkpoint_path(data_dir, job_id),
        json.dumps(payload, ensure_ascii=False, separators=(",", ":")),
    )


def clear_checkpoint(data_dir: Path, job_id: int) -> None:
    _checkpoint_path(data_dir, job_id).unlink(missing_ok=True)


# --- Gemini HTTP Client ---

def parse_quota_error(status_code: int, body_text: str, headers: httpx.Headers) -> Optional[GeminiQuotaError]:
    if status_code != 429 and "RESOURCE_EXHAUSTED" not in body_text:
        return None
    retry_after: Optional[float] = None
    hdr = headers.get("retry-after")
    if hdr:
        try:
            retry_after = float(hdr)
        except ValueError:
            pass
    if retry_after is None:
        m = re.search(r'"retryDelay"\s*:\s*"([\d.]+)s"', body_text, re.I)
        if m:
            retry_after = float(m.group(1))
    is_daily = bool(re.search(r"PerDay|per day|daily", body_text, re.I))
    reason = "Límite diario de Gemini confirmado" if is_daily else "Límite por minuto de Gemini confirmado"
    return GeminiQuotaError(reason, is_daily=is_daily, retry_after=retry_after)


def _extract_json_array(text: str) -> List[Dict[str, Any]]:
    raw = (text or "").strip()
    if raw.startswith("```"):
        raw = re.sub(r"^```(?:json)?\s*", "", raw, flags=re.I)
        raw = re.sub(r"\s*```$", "", raw)
    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError:
        # Attempt to extract outer JSON array if Gemini added stray text
        start = raw.find("[")
        end = raw.rfind("]")
        if start == -1 or end <= start:
            raise GeminiBatchFormatError("Gemini devolvió una respuesta JSON inválida o truncada")
        try:
            parsed = json.loads(raw[start : end + 1])
        except json.JSONDecodeError as exc:
            raise GeminiBatchFormatError(f"JSON truncado de Gemini: {exc}") from exc
    if not isinstance(parsed, list):
        raise GeminiBatchFormatError("Gemini no devolvió un array JSON de traducciones")
    return parsed


def _build_payload(
    system_prompt: str,
    context_before: List[str],
    batch_items: List[Dict[str, Any]],
    context_after: List[str],
    temperature: float,
) -> Dict[str, Any]:
    parts: List[str] = []
    if context_before:
        parts.append("CONTEXT BEFORE (reference only, do NOT translate):")
        parts.extend(f"- {ln}" for ln in context_before)
        parts.append("")
    parts.append("ITEMS TO TRANSLATE (return a JSON array with matching id and translated text):")
    parts.append(json.dumps(batch_items, ensure_ascii=False))
    if context_after:
        parts.append("")
        parts.append("CONTEXT AFTER (reference only, do NOT translate):")
        parts.extend(f"- {ln}" for ln in context_after)

    user_message = "\n".join(parts)
    return {
        "systemInstruction": {"parts": [{"text": system_prompt}]},
        "contents": [{"role": "user", "parts": [{"text": user_message}]}],
        "generationConfig": {
            "temperature": temperature,
            "responseMimeType": "application/json",
            "responseSchema": {
                "type": "ARRAY",
                "items": {
                    "type": "OBJECT",
                    "properties": {
                        "id": {"type": "INTEGER"},
                        "text": {"type": "STRING"},
                    },
                    "required": ["id", "text"],
                },
            },
        },
    }


async def _call_gemini_batch(
    client: httpx.AsyncClient,
    model: str,
    api_key: str,
    payload: Dict[str, Any],
    max_retries: int,
    retry_delay: int,
    retry_multiplier: int,
    stats: Dict[str, int],
) -> List[Dict[str, Any]]:
    url = f"{GEMINI_API_BASE}/{model}:generateContent"
    headers = {"x-goog-api-key": api_key, "Content-Type": "application/json"}

    attempt = 0
    while True:
        stats["api_calls"] += 1
        try:
            resp = await client.post(url, json=payload, headers=headers)
        except (httpx.TimeoutException, httpx.NetworkError) as exc:
            if attempt < max_retries:
                wait = retry_delay * (retry_multiplier ** attempt)
                attempt += 1
                stats["retries"] += 1
                logger.warning("Gemini network error (%s). Retrying in %ss (%d/%d)...", exc, wait, attempt, max_retries)
                await asyncio.sleep(wait)
                continue
            raise GeminiTemporaryError(f"Error de red con Gemini: {exc}") from exc

        if resp.status_code == 429 or "RESOURCE_EXHAUSTED" in resp.text:
            quota = parse_quota_error(resp.status_code, resp.text, resp.headers)
            if quota:
                raise quota

        if resp.status_code in RETRYABLE_HTTP:
            if attempt < max_retries:
                hdr_wait = resp.headers.get("retry-after")
                try:
                    wait = float(hdr_wait) if hdr_wait else float(retry_delay * (retry_multiplier ** attempt))
                except ValueError:
                    wait = float(retry_delay * (retry_multiplier ** attempt))
                wait = min(wait, 120.0)
                attempt += 1
                stats["retries"] += 1
                logger.warning("Gemini HTTP %d. Retrying in %.0fs (%d/%d)...", resp.status_code, wait, attempt, max_retries)
                await asyncio.sleep(wait)
                continue
            raise GeminiTemporaryError(f"Gemini devolvió HTTP {resp.status_code} tras {max_retries + 1} intentos")

        if resp.is_error:
            # Never echo API keys; truncate Google's error message safely
            try:
                msg = resp.json().get("error", {}).get("message", resp.text)
            except ValueError:
                msg = resp.text
            raise GeminiError(f"Gemini HTTP {resp.status_code}: {str(msg)[:180]}")

        data = resp.json()
        candidates = data.get("candidates") or []
        if not candidates:
            finish = data.get("promptFeedback", {}).get("blockReason") or "sin candidatos"
            raise GeminiBatchFormatError(f"Gemini bloqueó o no devolvió contenido ({finish})")
        parts = (candidates[0].get("content") or {}).get("parts") or []
        text = "".join(p.get("text", "") for p in parts if isinstance(p, dict))
        return _extract_json_array(text)


async def translate_subtitle_file(
    source_path: Path,
    target_path: Path,
    source_lang: str,
    cfg: Dict[str, Any],
    data_dir: Path,
    job_id: int,
    on_progress: Optional[Callable[[int, int], None]] = None,
) -> Dict[str, Any]:
    api_key = cfg.get("api_key") or ""
    if not api_key:
        raise GeminiError("Falta configurar la API key de Gemini en Configuración")

    parsed = parse_subtitle_file(source_path)
    entries = parsed["entries"]
    total = len(entries)
    if total == 0:
        raise ValueError("El subtítulo no contiene líneas traducibles")

    is_ass = parsed["format"] == "ass"
    source_sha = parsed["raw_sha"]
    preserve_breaks = bool(cfg.get("preserve_line_breaks", True))
    max_batch = max(1, int(cfg.get("max_batch_size", 20)))
    ctx_before_n = max(0, int(cfg.get("context_before", 3)))
    ctx_after_n = max(0, int(cfg.get("context_after", 3)))
    ctx_use_tr = bool(cfg.get("context_use_translated", True))
    model = cfg.get("model") or "gemini-3.5-flash-lite"
    target_lang = cfg.get("target_lang") or "es-MX"
    timeout = float(cfg.get("request_timeout", 300))

    system_prompt = (
        (cfg.get("prompt") or "")
        .replace("{sourceLanguage}", source_lang)
        .replace("{targetLanguage}", target_lang)
    )

    translations: Dict[int, str] = load_checkpoint(data_dir, job_id, source_sha)
    if translations:
        logger.info("Job %d: resuming from checkpoint (%d/%d lines)", job_id, len(translations), total)

    # Pre-fill purely empty/whitespace entries without wasting tokens
    for entry in entries:
        idx = entry["id"]
        if idx not in translations and not entry["text"].strip():
            translations[idx] = entry["text"]

    stats = {"api_calls": 0, "retries": 0, "batches": 0}
    if on_progress:
        on_progress(len(translations), total)

    async def process_chunk(
        client: httpx.AsyncClient,
        chunk: List[Dict[str, Any]],
        strict_tags: bool,
    ) -> Dict[int, str]:
        first_id = chunk[0]["id"]
        last_id = chunk[-1]["id"]

        before_ctx: List[str] = []
        if ctx_before_n > 0:
            for j in range(max(0, first_id - ctx_before_n), first_id):
                txt = translations.get(j) if (ctx_use_tr and j in translations) else entries[j]["text"]
                clean = ASS_TAG_RE.sub("", txt).replace(r"\N", " ").replace("\n", " ").strip()
                if clean:
                    before_ctx.append(clean[:180])

        after_ctx: List[str] = []
        if ctx_after_n > 0:
            for j in range(last_id + 1, min(total, last_id + 1 + ctx_after_n)):
                clean = ASS_TAG_RE.sub("", entries[j]["text"]).replace(r"\N", " ").replace("\n", " ").strip()
                if clean:
                    after_ctx.append(clean[:180])

        masked_items = []
        masks: Dict[int, Dict[str, str]] = {}
        orig_by_id: Dict[int, str] = {}
        for item in chunk:
            masked, m_map = mask_text(item["text"], is_ass=is_ass, preserve_line_breaks=preserve_breaks)
            masked_items.append({"id": item["id"], "text": masked})
            masks[item["id"]] = m_map
            orig_by_id[item["id"]] = item["text"]

        payload = _build_payload(
            system_prompt=system_prompt,
            context_before=before_ctx,
            batch_items=masked_items,
            context_after=after_ctx,
            temperature=float(cfg.get("temperature", 0.2)),
        )
        raw_items = await _call_gemini_batch(
            client=client,
            model=model,
            api_key=api_key,
            payload=payload,
            max_retries=int(cfg.get("max_retries", 2)),
            retry_delay=int(cfg.get("retry_delay", 25)),
            retry_multiplier=int(cfg.get("retry_delay_multiplier", 2)),
            stats=stats,
        )

        by_id: Dict[int, str] = {}
        for obj in raw_items:
            if not isinstance(obj, dict) or "id" not in obj or "text" not in obj:
                continue
            try:
                eid = int(obj["id"])
            except (TypeError, ValueError):
                continue
            if eid in orig_by_id:
                by_id[eid] = str(obj["text"])

        missing = [item["id"] for item in chunk if item["id"] not in by_id]
        if missing:
            raise GeminiBatchFormatError(f"Gemini omitió {len(missing)}/{len(chunk)} líneas del lote")

        resolved: Dict[int, str] = {}
        for item in chunk:
            eid = item["id"]
            resolved[eid] = unmask_text(
                original=orig_by_id[eid],
                translated=by_id[eid],
                mapping=masks[eid],
                is_ass=is_ass,
                preserve_line_breaks=preserve_breaks,
                strict_tags=strict_tags,
            )
        return resolved

    async def run_with_split(client: httpx.AsyncClient, chunk: List[Dict[str, Any]]) -> None:
        try:
            strict = len(chunk) > 1
            res = await process_chunk(client, chunk, strict_tags=strict)
            translations.update(res)
            stats["batches"] += 1
            save_checkpoint(data_dir, job_id, source_sha, translations)
            if on_progress:
                on_progress(len(translations), total)
        except GeminiBatchFormatError as exc:
            if len(chunk) <= 1:
                raise
            mid = len(chunk) // 2
            stats["retries"] += 1
            logger.warning(
                "Batch format error (%s) on size %d; splitting into %d + %d.",
                exc, len(chunk), mid, len(chunk) - mid,
            )
            await run_with_split(client, chunk[:mid])
            await run_with_split(client, chunk[mid:])

    pending = [e for e in entries if e["id"] not in translations]
    async with httpx.AsyncClient(timeout=timeout) as client:
        for i in range(0, len(pending), max_batch):
            chunk = pending[i : i + max_batch]
            await run_with_split(client, chunk)

    # Render atomically and clean checkpoint
    final_text = render_subtitle(parsed, translations)
    _atomic_write(target_path, final_text)
    clear_checkpoint(data_dir, job_id)

    chars_translated = sum(len(e["text"]) for e in entries)
    return {
        "total_lines": total,
        "chars_translated": chars_translated,
        "model": model,
        "api_calls": stats["api_calls"],
        "retries": stats["retries"],
        "batches": stats["batches"],
    }


async def test_gemini_connection(api_key: str, model: str) -> Dict[str, Any]:
    if not api_key:
        raise ValueError("Falta API key de Gemini")
    model = (model or "gemini-3.5-flash-lite").strip()
    url = f"{GEMINI_API_BASE}/{model}:generateContent"
    payload = {
        "contents": [{"role": "user", "parts": [{"text": "Reply with OK"}]}],
        "generationConfig": {"temperature": 0.0, "maxOutputTokens": 5},
    }
    async with httpx.AsyncClient(timeout=15.0) as client:
        resp = await client.post(
            url,
            json=payload,
            headers={"x-goog-api-key": api_key, "Content-Type": "application/json"},
        )
    if resp.is_error:
        try:
            msg = resp.json().get("error", {}).get("message", resp.text)
        except ValueError:
            msg = resp.text
        raise RuntimeError(f"HTTP {resp.status_code}: {str(msg)[:180]}")
    return {"ok": True, "model": model}
