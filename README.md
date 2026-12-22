# SubManager

Lightweight, standalone subtitle extractor and **direct Google Gemini translator** for Sonarr, Radarr, and local media libraries. Designed for low RAM usage (~55–65 MiB) and minimal SSD write wear (no Hangfire, no persistent WAL churn).

## Features

- **Direct Gemini API integration** with structured JSON output (`responseSchema`), configurable model (default: `gemini-3.5-flash-lite`), batch size, surrounding context window (`3` before / `3` after, using already translated context), temperature, prompt, and retry/backoff rules.
- **Smart ASS/SSA & SRT/VTT handling**:
  - Embedded subtitle track scoring & extraction via `ffmpeg`/`ffprobe`
  - ASS sign deduplication (`SUBM_SIGN_N`), OP/ED/karaoke/vector-draw filtering, and SHA-256 round-trip validation
  - Reversible masking of inline ASS override tags (`{...}`) and line breaks (`\N`, `\n`, `\h`)
  - Graceful multiline collapse fallback on SRT when the model alters line-break counts
- **Resilience & quota management**:
  - Per-job atomic JSON checkpointing (resumes mid-episode after HTTP 503/429 or restarts)
  - Automatic batch splitting (`20 → 10 → 5 → 1`) on truncated/unparsable JSON or missing lines
  - Automatic pause on Gemini daily/minute quota exhaustion (`PerDay` resets at midnight Pacific Time, `PerMinute` respects `retryDelay`)
  - Daily translation limit, manual & automatic queue modes
- **Sonarr & Radarr catalog + filesystem fallback**:
  - RAM-cached catalog (zero unnecessary SQLite churn)
  - Optional path prefix remapping
  - Works out-of-the-box with folder scanning even without Sonarr/Radarr
- **Web UI**:
  - Library browser (Anime / Series / Movies) with manual track selector
  - Queue & job history with checkpoint badge and one-click retry
  - **Statistics dashboard** with SVG daily chart, category breakdown, and model usage
  - **Settings page** to configure Gemini, Sonarr, Radarr, prompt, batching, and limits from scratch (API keys are masked and never echoed back)

## Quick Start (Docker Compose)

```yaml
services:
  submanager:
    image: ghcr.io/<owner>/submanager:latest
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
          memory: 256M
```

1. Start the container: `docker compose up -d`
2. Open `http://<host>:9877`
3. Go to **Configuración**, enter your Gemini API key (and optionally Sonarr/Radarr URLs & API keys), click **Probar**, and save.

Environment variables (see `.env.example`) can also bootstrap any setting automatically when the corresponding UI field is empty.

## Development & Tests

```bash
python3 -m unittest discover -s tests -v
```

Docker images are built and published automatically to `ghcr.io` by GitHub Actions (`.github/workflows/docker.yml`).

## Security Notes

- API keys entered in the UI are stored in `/app/data/submanager.db` (keep `./data` private) and are never returned in API responses.
- Never commit `.env`, `./data`, or subtitle/media files to version control.
- Restrict access with a reverse proxy / VPN if exposing outside your LAN.

## License

MIT
