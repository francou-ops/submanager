import re
from pathlib import Path
from typing import Any, Dict, List, Optional

import httpx

from .config import get_setting

VIDEO_EXTS = (".mkv", ".mp4", ".avi", ".m4v", ".webm")
EPISODE_RE = re.compile(r"[Ss](\d{1,2})[Ee](\d{1,3})")


def _normalize_url(url: str) -> str:
    url = (url or "").strip().rstrip("/")
    if url and not re.match(r"^https?://", url, re.I):
        url = "http://" + url
    return url


def _map_path(remote_path: str, path_from: str, media_root: str) -> str:
    if not remote_path:
        return ""
    p = remote_path.replace("\\", "/")
    src = (path_from or "").replace("\\", "/").rstrip("/")
    dst = (media_root or "/data").replace("\\", "/").rstrip("/")
    if src and p.startswith(src):
        rel = p[len(src):].lstrip("/")
        return f"{dst}/{rel}" if rel else dst
    return p


def _is_anime(path: str, keywords_csv: str, series_type: str = "") -> bool:
    if series_type.lower() == "anime":
        return True
    low = (path or "").lower()
    keywords = [k.strip().lower() for k in (keywords_csv or "/anime/").split(",") if k.strip()]
    return any(k in low for k in keywords)


def _find_video_file_in_dir(folder: Path, file_name: Optional[str]) -> Optional[str]:
    if not folder.exists():
        return None
    if file_name:
        for ext in VIDEO_EXTS:
            p = folder / f"{file_name}{ext}"
            if p.exists():
                return str(p)
        try:
            for f in folder.iterdir():
                if f.is_file() and f.suffix.lower() in VIDEO_EXTS and f.stem == file_name:
                    return str(f)
        except OSError:
            pass
    # Fallback for movie folders when filename differs slightly
    try:
        vids = [f for f in folder.iterdir() if f.is_file() and f.suffix.lower() in VIDEO_EXTS]
        if len(vids) == 1:
            return str(vids[0])
    except OSError:
        pass
    return None


def _fetch_sonarr(url: str, api_key: str, path_from: str, media_root: str, anime_kw: str) -> List[Dict[str, Any]]:
    base = _normalize_url(url)
    headers = {"X-Api-Key": api_key}
    shows: List[Dict[str, Any]] = []
    with httpx.Client(timeout=20.0, headers=headers) as client:
        series_res = client.get(f"{base}/api/v3/series")
        series_res.raise_for_status()
        series_list = series_res.json()

        for sh in series_list:
            sid = int(sh["id"])
            raw_path = sh.get("path") or ""
            mapped_show_path = _map_path(raw_path, path_from, media_root)
            cat = "anime" if _is_anime(mapped_show_path, anime_kw, sh.get("seriesType") or "") else "series"

            eps_res = client.get(f"{base}/api/v3/episode", params={"seriesId": sid})
            eps_res.raise_for_status()
            files_res = client.get(f"{base}/api/v3/episodefile", params={"seriesId": sid})
            files_res.raise_for_status()
            file_map = {int(f["id"]): f for f in files_res.json()}

            seasons_map: Dict[int, List[Dict[str, Any]]] = {}
            for ep in eps_res.json():
                if not ep.get("hasFile"):
                    continue
                ef = file_map.get(int(ep.get("episodeFileId") or 0))
                if not ef:
                    continue
                season_num = int(ep.get("seasonNumber") or 0)
                ep_num = int(ep.get("episodeNumber") or 0)
                raw_ep_path = ef.get("path") or ""
                if raw_ep_path:
                    vpath = _map_path(raw_ep_path, path_from, media_root)
                else:
                    rel = (ef.get("relativePath") or "").lstrip("/")
                    vpath = f"{mapped_show_path}/{rel}" if rel else ""
                if not vpath or not Path(vpath).exists():
                    continue
                seasons_map.setdefault(season_num, []).append(
                    {
                        "id": int(ep["id"]),
                        "episode_number": ep_num,
                        "title": ep.get("title") or f"Episode {ep_num}",
                        "video_path": vpath,
                    }
                )

            if not seasons_map:
                continue
            seasons = []
            for snum in sorted(seasons_map):
                eps = sorted(seasons_map[snum], key=lambda x: (x["episode_number"], x["id"]))
                seasons.append(
                    {
                        "id": sid * 1000 + snum,
                        "season_number": snum,
                        "episodes": eps,
                    }
                )
            shows.append(
                {
                    "id": sid,
                    "title": sh.get("title") or Path(mapped_show_path).name,
                    "category": cat,
                    "path": mapped_show_path,
                    "seasons": seasons,
                }
            )
    shows.sort(key=lambda x: x["title"].lower())
    return shows


def _fetch_radarr(url: str, api_key: str, path_from: str, media_root: str) -> List[Dict[str, Any]]:
    base = _normalize_url(url)
    headers = {"X-Api-Key": api_key}
    movies: List[Dict[str, Any]] = []
    with httpx.Client(timeout=20.0, headers=headers) as client:
        res = client.get(f"{base}/api/v3/movie")
        res.raise_for_status()
        for mv in res.json():
            if not mv.get("hasFile"):
                continue
            mf = mv.get("movieFile") or {}
            raw_path = mf.get("path") or ""
            if raw_path:
                vpath = _map_path(raw_path, path_from, media_root)
            else:
                folder = _map_path(mv.get("path") or "", path_from, media_root)
                rel = (mf.get("relativePath") or "").lstrip("/")
                vpath = f"{folder}/{rel}" if rel else (_find_video_file_in_dir(Path(folder), None) or "")
            if not vpath or not Path(vpath).exists():
                continue
            movies.append(
                {
                    "id": int(mv["id"]),
                    "title": mv.get("title") or Path(vpath).stem,
                    "video_path": vpath,
                }
            )
    movies.sort(key=lambda x: x["title"].lower())
    return movies


def _stable_id(text: str) -> int:
    # Deterministic positive 31-bit integer ID for filesystem fallback mode
    import hashlib

    return int(hashlib.blake2b(text.encode("utf-8"), digest_size=4).hexdigest(), 16) & 0x7FFFFFFF


def _scan_shows_fs(base_dir: Path, category: str) -> List[Dict[str, Any]]:
    if not base_dir.is_dir():
        return []
    shows: List[Dict[str, Any]] = []
    for show_dir in sorted(base_dir.iterdir(), key=lambda p: p.name.lower()):
        if not show_dir.is_dir() or show_dir.name.startswith("."):
            continue
        seasons_map: Dict[int, List[Dict[str, Any]]] = {}
        try:
            for item in show_dir.rglob("*"):
                if not item.is_file() or item.suffix.lower() not in VIDEO_EXTS or item.name.startswith("._"):
                    continue
                m = EPISODE_RE.search(item.stem)
                if not m:
                    continue
                snum, epnum = int(m.group(1)), int(m.group(2))
                ep_title = item.stem
                seasons_map.setdefault(snum, []).append(
                    {
                        "id": _stable_id(str(item)),
                        "episode_number": epnum,
                        "title": ep_title,
                        "video_path": str(item),
                    }
                )
        except OSError:
            continue
        if not seasons_map:
            continue
        show_id = _stable_id(str(show_dir))
        seasons = [
            {
                "id": _stable_id(f"{show_dir}:S{snum}"),
                "season_number": snum,
                "episodes": sorted(seasons_map[snum], key=lambda x: (x["episode_number"], x["video_path"])),
            }
            for snum in sorted(seasons_map)
        ]
        shows.append(
            {
                "id": show_id,
                "title": show_dir.name,
                "category": category,
                "path": str(show_dir),
                "seasons": seasons,
            }
        )
    return shows


def _scan_movies_fs(base_dir: Path) -> List[Dict[str, Any]]:
    if not base_dir.is_dir():
        return []
    movies: List[Dict[str, Any]] = []
    for entry in sorted(base_dir.iterdir(), key=lambda p: p.name.lower()):
        if entry.name.startswith("."):
            continue
        if entry.is_file() and entry.suffix.lower() in VIDEO_EXTS:
            movies.append({"id": _stable_id(str(entry)), "title": entry.stem, "video_path": str(entry)})
        elif entry.is_dir():
            vids = sorted(
                f for f in entry.rglob("*")
                if f.is_file() and f.suffix.lower() in VIDEO_EXTS and not f.name.startswith("._")
            )
            if vids:
                # Pick largest video file in the movie directory
                main_vid = max(vids, key=lambda p: p.stat().st_size if p.exists() else 0)
                movies.append({"id": _stable_id(str(main_vid)), "title": entry.name, "video_path": str(main_vid)})
    return movies


def load_catalog() -> Dict[str, Any]:
    """Loads media catalog using Sonarr/Radarr APIs when configured, or filesystem fallback."""
    backend = get_setting("catalog_backend", "auto").lower()
    media_root = get_setting("media_root", "/data")
    anime_kw = get_setting("anime_path_keywords", "/anime/")
    sonarr_url = get_setting("sonarr_url", "")
    sonarr_key = get_setting("sonarr_api_key", "")
    sonarr_from = get_setting("sonarr_path_from", "")
    radarr_url = get_setting("radarr_url", "")
    radarr_key = get_setting("radarr_api_key", "")
    radarr_from = get_setting("radarr_path_from", "")

    shows: List[Dict[str, Any]] = []
    movies: List[Dict[str, Any]] = []
    sources: Dict[str, str] = {"shows": "none", "movies": "none"}
    errors: List[str] = []

    use_sonarr = backend in ("auto", "arr") and bool(sonarr_url and sonarr_key)
    use_radarr = backend in ("auto", "arr") and bool(radarr_url and radarr_key)

    if use_sonarr:
        try:
            shows = _fetch_sonarr(sonarr_url, sonarr_key, sonarr_from, media_root, anime_kw)
            sources["shows"] = "sonarr"
        except Exception as exc:
            errors.append(f"Sonarr: {str(exc)[:140]}")
            if backend == "auto":
                shows = _scan_shows_fs(Path(media_root) / "anime", "anime") + _scan_shows_fs(
                    Path(media_root) / "series", "series"
                )
                sources["shows"] = "filesystem (fallback)"
    elif backend in ("auto", "fs"):
        shows = _scan_shows_fs(Path(media_root) / "anime", "anime") + _scan_shows_fs(
            Path(media_root) / "series", "series"
        )
        sources["shows"] = "filesystem"

    if use_radarr:
        try:
            movies = _fetch_radarr(radarr_url, radarr_key, radarr_from, media_root)
            sources["movies"] = "radarr"
        except Exception as exc:
            errors.append(f"Radarr: {str(exc)[:140]}")
            if backend == "auto":
                movies = _scan_movies_fs(Path(media_root) / "movies")
                sources["movies"] = "filesystem (fallback)"
    elif backend in ("auto", "fs"):
        movies = _scan_movies_fs(Path(media_root) / "movies")
        sources["movies"] = "filesystem"

    return {"shows": shows, "movies": movies, "sources": sources, "errors": errors}


def test_arr_connection(kind: str, url: str, api_key: str) -> Dict[str, Any]:
    base = _normalize_url(url)
    if not base or not api_key:
        raise ValueError(f"Falta URL o API key de {kind.title()}")
    with httpx.Client(timeout=10.0, headers={"X-Api-Key": api_key}) as client:
        res = client.get(f"{base}/api/v3/system/status")
        res.raise_for_status()
        info = res.json()
    return {
        "ok": True,
        "app": info.get("appName") or kind.title(),
        "version": info.get("version") or "unknown",
    }
