# SubManager

Lightweight, standalone subtitle extractor and **multi-provider AI translator** written in **Go** (single static binary + embedded Web UI + `ffmpeg`). Designed for **minimal RAM usage (~10–20 MiB)** and **low SSD write wear** (pure-Go SQLite with `journal_mode=DELETE`, no Hangfire, no persistent WAL churn).

## Features

- **Zero-config first boot**: start the container with no API keys and configure everything directly from the **Configuración** tab in the web UI.
- **3 Translation Providers** (switchable & testable in the UI):
  1. **Google Gemini** *(default: `gemini-3.5-flash-lite`)* — structured JSON (`responseSchema`)
  2. **OpenAI-compatible** — works with **OpenAI, Ollama, OpenRouter, Groq, DeepSeek, LM Studio**, etc.
  3. **LibreTranslate** — self-hosted or hosted instance (optional API key)
- **Smart ASS/SSA & SRT/VTT handling**:
  - Embedded subtitle track scoring & extraction via `ffprobe`/`ffmpeg`
  - ASS sign deduplication (`SUBM_SIGN_N`), OP/ED/karaoke/vector-draw filtering, and SHA-256 round-trip validation
  - Reversible masking of inline ASS override tags (`{...}`) and line breaks (`\N`, `\n`, `\h`)
  - Graceful multiline collapse fallback on SRT when the model alters line-break counts
- **Resilience & quota management**:
  - Per-job atomic JSON checkpointing (resumes mid-episode after HTTP 503/429 or restarts)
  - Automatic batch splitting (`20 → 10 → 5 → 1`) on truncated/unparsable JSON or missing lines
  - Automatic pause on daily/minute quota exhaustion (`PerDay` resets at midnight Pacific Time, `PerMinute` respects `retryDelay` / `Retry-After`)
  - Daily translation limit, manual & automatic queue modes
- **Sonarr & Radarr catalog + filesystem fallback**:
  - RAM-cached catalog (zero extra SQLite churn)
  - Optional remote path prefix remapping
  - Works out-of-the-box by scanning `/data/anime`, `/data/series`, and `/data/movies` even without Sonarr/Radarr
- **Built-in Web UI**:
  - **Anime / Series / Películas**: browse missing subtitles and pick exact embedded tracks
  - **Cola / Historial**: live progress, checkpoint badge, duration, retries, and one-click retry
  - **Estadísticas**: KPI cards + offline SVG daily chart (`7d` / `14d` / `30d` / `60d`), category & model breakdown
  - **Configuración**: providers, keys (masked, never echoed back), prompt, batching, context, retries, Sonarr, Radarr, and **Probar** buttons

## Quick Start (Docker Compose)

```yaml
services:
  submanager:
    image: ghcr.io/francou-ops/submanager:go-latest
    container_name: submanager
    restart: unless-stopped
    ports:
      - "9877:9877"
    environment:
      - TZ=UTC
      - DATA_DIR=/app/data
      - MEDIA_ROOT=/data
      - TARGET_LANG=es-MX
    volumes:
      - /path/to/media:/data
      - ./data:/app/data
    deploy:
      resources:
        limits:
          memory: 128M
```

1. Start the container: `docker compose up -d`
2. Open `http://<host>:9877`
3. Go to **Configuración**, pick your translation provider, enter your API key (and optionally Sonarr/Radarr URLs & API keys), click **Probar**, and save.

## Configuration Reference

Every option can be set from the **Configuración** tab. Optional environment variables act as bootstrap defaults when the UI field is empty (see `.env.example`):

| Setting (UI) | Env Var | Default | Description |
|---|---|---|---|
| Proveedor activo | `TRANSLATION_PROVIDER` | `gemini` | `gemini`, `openai`, or `libretranslate` |
| API Key de Gemini | `GEMINI_API_KEY` | *(empty)* | Google AI Studio key |
| Modelo Gemini | `GEMINI_MODEL` | `gemini-3.5-flash-lite` | Gemini model ID |
| Base URL (OpenAI-compatible) | `OPENAI_BASE_URL` | `https://api.openai.com/v1` | Any OpenAI-compatible endpoint |
| API Key (OpenAI-compatible) | `OPENAI_API_KEY` | *(empty)* | Bearer token |
| Modelo (OpenAI-compatible) | `OPENAI_MODEL` | `gpt-4o-mini` | Model name |
| URL de LibreTranslate | `LIBRETRANSLATE_URL` | *(empty)* | Base URL of LibreTranslate server |
| API Key LibreTranslate | `LIBRETRANSLATE_API_KEY` | *(empty)* | Optional API key |
| Idioma destino | `TARGET_LANG` | `es-MX` | BCP-47 target language code |
| Tamaño de lote | — | `20` | Subtitle lines sent per batch (`1–100`) |
| Contexto antes / después | — | `3` / `3` | Surrounding lines included as read-only context |
| Temperatura | — | `0.2` | Model sampling temperature (`0.0–1.5`) |
| Reintentos / Delay / Multiplicador | — | `2` / `25s` / `2x` | Exponential backoff on HTTP 408/425/5xx |
| Timeout HTTP | — | `300s` | Per-request timeout (`15–600s`) |
| Preservar saltos de línea | — | `true` | Keeps `\N` / multiline breaks when possible |
| Origen del catálogo | `CATALOG_BACKEND` | `auto` | `auto`, `arr` (Sonarr/Radarr only), or `fs` |
| Ruta raíz de medios | `MEDIA_ROOT` | `/data` | Path inside the container where media is mounted |
| Palabras clave Anime | `ANIME_PATH_KEYWORDS` | `/anime/` | Comma-separated path markers for Anime tab |
| Sonarr URL / API Key / Prefijo | `SONARR_URL` / `SONARR_API_KEY` / `SONARR_PATH_FROM` | *(empty)* | Optional Sonarr v3 integration & path remap |
| Radarr URL / API Key / Prefijo | `RADARR_URL` / `RADARR_API_KEY` / `RADARR_PATH_FROM` | *(empty)* | Optional Radarr v3 integration & path remap |
| Modo automático | — | `false` | Scans & queues missing subs every 30 min |
| Tope diario | — | `40` | Max translated files per day (`1–500`) |
| Borrar origen al terminar | — | `true` | Removes extracted source sub after success |

## Development & Tests

```bash
go test ./... -v
```

Docker images are built and published automatically to `ghcr.io` by GitHub Actions (`.github/workflows/docker.yml`).

## Security Notes

- API keys saved in the UI are stored in `/app/data/submanager.db` (keep `./data` private) and are **never returned** in API responses.
- Never commit `.env`, `./data`, databases, or media/subtitle files.
- Put SubManager behind a reverse proxy or VPN if exposing outside your LAN.

## License

MIT
