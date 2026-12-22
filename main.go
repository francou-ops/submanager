package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/francou-ops/submanager/internal/ass"
	"github.com/francou-ops/submanager/internal/catalog"
	"github.com/francou-ops/submanager/internal/config"
	"github.com/francou-ops/submanager/internal/probe"
	"github.com/francou-ops/submanager/internal/translator"
)

//go:embed static/index.html
var staticFS embed.FS

var (
	store       *config.Store
	workerMu      sync.Mutex
	workerState   = "Idle"
	workerItem    = ""
	workerDone    = 0
	workerTotal   = 0
	workerLastSrc = ""
	workerLastTr  = ""
	workerRecent  []translator.LinePreview

	libMu   sync.Mutex
	libTS   time.Time
	libData map[string]any

	enMarkers = []string{".en.", ".eng.", ".en-us.", ".en-gb."}
	esMarkers = []string{".es-mx.", ".es.", ".spa.", ".es-es.", ".es-la.", ".es-419.", ".lat.", ".spl."}
	subExts   = map[string]bool{".srt": true, ".ass": true, ".ssa": true, ".vtt": true}
)

func main() {
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "/app/data"
	}
	var err error
	store, err = config.OpenStore(dataDir)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.DB.Close()

	_, _ = store.DB.Exec("UPDATE jobs SET status='queued', message='Reencolado tras reinicio' WHERE status IN ('extracting','translating')")
	go workerLoop()
	go autoLoop()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /api/status", handleStatus)
	mux.HandleFunc("GET /api/settings", handleGetSettings)
	mux.HandleFunc("POST /api/settings", handleSaveSettings)
	mux.HandleFunc("POST /api/settings/test/{kind}", handleTestConn)
	mux.HandleFunc("GET /api/models/gemini", handleListGeminiModels)
	mux.HandleFunc("GET /api/stats", handleStats)
	mux.HandleFunc("GET /api/library", handleLibrary)
	mux.HandleFunc("POST /api/rescan", handleRescan)
	mux.HandleFunc("POST /api/mode", handleMode)
	mux.HandleFunc("POST /api/queue/resume", handleResume)
	mux.HandleFunc("POST /api/queue/clear", handleClearQueue)
	mux.HandleFunc("GET /api/jobs", handleJobs)
	mux.HandleFunc("POST /api/jobs/{id}/retry", handleRetryJob)
	mux.HandleFunc("POST /api/translate/episode/{id}", handleTranslateEpisode)
	mux.HandleFunc("POST /api/translate/season/{showId}/{seasonNum}", handleTranslateSeason)
	mux.HandleFunc("POST /api/translate/show/{showId}", handleTranslateShow)
	mux.HandleFunc("POST /api/translate/movie/{id}", handleTranslateMovie)

	sub, _ := fs.Sub(staticFS, "static")
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			http.Error(w, "ui missing", 500)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})

	addr := ":9877"
	log.Printf("SubManager (Go) listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"detail": msg})
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	var one int
	if err := store.DB.QueryRow("SELECT 1 FROM settings LIMIT 1").Scan(&one); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func getPauseInfo() (bool, string, string, string) {
	raw := store.Get("paused_until")
	reason := store.Get("pause_reason")
	if raw == "" {
		return false, "", "", ""
	}
	until, err := time.ParseInLocation("2006-01-02T15:04:05", raw, time.Local)
	if err != nil || time.Now().After(until) {
		_ = store.Set("paused_until", "")
		_ = store.Set("pause_reason", "")
		return false, "", "", ""
	}
	secs := int(time.Until(until).Seconds())
	hrs, rem := secs/3600, secs%3600
	mins := rem / 60
	ri := fmt.Sprintf("%dm", max(1, mins))
	if hrs > 0 {
		ri = fmt.Sprintf("%dh %dm", hrs, mins)
	}
	return true, until.Format("2006-01-02 15:04"), reason, ri
}

func translatedToday() int {
	var c int
	_ = store.DB.QueryRow("SELECT count FROM daily_stats WHERE day = ?", config.TodayStr()).Scan(&c)
	return c
}

func findExternalSubs(videoPath string) (es, en string) {
	dir := filepath.Dir(videoPath)
	base := filepath.Base(videoPath)
	stem := strings.ToLower(strings.TrimSuffix(base, filepath.Ext(base)))
	tlang := strings.ToLower(store.Get("target_lang"))
	markers := esMarkers
	if !strings.HasPrefix(tlang, "es") {
		short := strings.Split(tlang, "-")[0]
		markers = []string{"." + tlang + ".", "." + short + "."}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", ""
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		nl := strings.ToLower(e.Name())
		if !strings.HasPrefix(nl, stem) || !subExts[strings.ToLower(filepath.Ext(nl))] {
			continue
		}
		tail := nl[len(stem):]
		if !strings.HasPrefix(tail, ".") {
			continue
		}
		for _, m := range markers {
			if strings.Contains(tail, m) {
				es = filepath.Join(dir, e.Name())
				break
			}
		}
		if es == "" {
			for _, m := range enMarkers {
				if strings.Contains(tail, m) {
					en = filepath.Join(dir, e.Name())
					break
				}
			}
		}
	}
	return es, en
}

func cachedProbe(videoPath string) probe.Result {
	info, err := os.Stat(videoPath)
	if err != nil {
		return probe.Result{Tracks: []probe.Track{}}
	}
	var mtime float64
	var size int64
	var tracksJSON string
	var hasEmb int
	var best sql.NullInt64
	err = store.DB.QueryRow("SELECT mtime, size, tracks_json, has_embedded_es, best_en_index FROM probe_cache WHERE file_path=?", videoPath).
		Scan(&mtime, &size, &tracksJSON, &hasEmb, &best)
	if err == nil && size == info.Size() && (mtime-float64(info.ModTime().Unix()) < 1 && float64(info.ModTime().Unix())-mtime < 1) {
		var tracks []probe.Track
		if json.Unmarshal([]byte(tracksJSON), &tracks) == nil {
			res := probe.Result{Tracks: tracks, HasEmbeddedES: hasEmb != 0}
			if best.Valid {
				idx := int(best.Int64)
				res.BestEnIndex = &idx
			}
			return res
		}
	}
	pr := probe.Probe(videoPath, store.Get("target_lang"))
	tb, _ := json.Marshal(pr.Tracks)
	var bval any = nil
	if pr.BestEnIndex != nil {
		bval = *pr.BestEnIndex
	}
	emb := 0
	if pr.HasEmbeddedES {
		emb = 1
	}
	_, _ = store.DB.Exec(`INSERT OR REPLACE INTO probe_cache (file_path, mtime, size, tracks_json, has_embedded_es, best_en_index, updated_at) VALUES (?,?,?,?,?,?,?)`,
		videoPath, float64(info.ModTime().Unix()), info.Size(), string(tb), emb, bval, config.NowStr())
	return pr
}

func activeJobs() map[string]string {
	out := map[string]string{}
	rows, err := store.DB.Query("SELECT media_type, media_id, status FROM jobs WHERE status IN ('queued','extracting','translating') ORDER BY id DESC")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var mt, mid int
		var st string
		if rows.Scan(&mt, &mid, &st) == nil {
			key := fmt.Sprintf("%d:%d", mt, mid)
			if _, exists := out[key]; !exists {
				out[key] = st
			}
		}
	}
	return out
}

func getLibrary(force bool) map[string]any {
	libMu.Lock()
	defer libMu.Unlock()
	if !force && libData != nil && time.Since(libTS) < 60*time.Second {
		return libData
	}
	cat := catalog.Load(
		store.Get("catalog_backend"), store.Get("media_root"), store.Get("anime_path_keywords"),
		store.Get("sonarr_url"), store.Get("sonarr_api_key"), store.Get("sonarr_path_from"),
		store.Get("radarr_url"), store.Get("radarr_api_key"), store.Get("radarr_path_from"),
	)
	amap := activeJobs()
	var anime, series []map[string]any
	pAnime, pSeries, pMovies := 0, 0, 0

	for _, sh := range cat.Shows {
		var seasons []map[string]any
		shMiss, shTot := 0, 0
		for _, se := range sh.Seasons {
			var eps []map[string]any
			seMiss := 0
			for _, ep := range se.Episodes {
				shTot++
				es, en := findExternalSubs(ep.VideoPath)
				hasES := es != ""
				pr := probe.Result{Tracks: []probe.Track{}}
				if !hasES {
					pr = cachedProbe(ep.VideoPath)
					if pr.HasEmbeddedES {
						hasES = true
					}
				}
				st := "no_en"
				if js, ok := amap[fmt.Sprintf("3:%d", ep.ID)]; ok {
					st = js
				} else if hasES {
					st = "done"
				} else if en != "" || pr.BestEnIndex != nil {
					st = "missing"
					seMiss++
				}
				eps = append(eps, map[string]any{
					"id": ep.ID, "episode_number": ep.EpisodeNumber, "title": ep.Title,
					"video_path": ep.VideoPath, "status": st, "has_external_en": en != "",
					"has_embedded_es": pr.HasEmbeddedES, "tracks": pr.Tracks, "best_en_index": pr.BestEnIndex,
				})
			}
			shMiss += seMiss
			seasons = append(seasons, map[string]any{
				"id": se.ID, "season_number": se.SeasonNumber, "missing": seMiss, "total": len(eps), "episodes": eps,
			})
		}
		item := map[string]any{
			"id": sh.ID, "title": sh.Title, "category": sh.Category, "missing": shMiss, "total": shTot, "seasons": seasons,
		}
		if sh.Category == "anime" {
			pAnime += shMiss
			anime = append(anime, item)
		} else {
			pSeries += shMiss
			series = append(series, item)
		}
	}
	var movies []map[string]any
	for _, mv := range cat.Movies {
		es, en := findExternalSubs(mv.VideoPath)
		hasES := es != ""
		pr := probe.Result{Tracks: []probe.Track{}}
		if !hasES {
			pr = cachedProbe(mv.VideoPath)
			if pr.HasEmbeddedES {
				hasES = true
			}
		}
		st := "no_en"
		if js, ok := amap[fmt.Sprintf("1:%d", mv.ID)]; ok {
			st = js
		} else if hasES {
			st = "done"
		} else if en != "" || pr.BestEnIndex != nil {
			st = "missing"
			pMovies++
		}
		movies = append(movies, map[string]any{
			"id": mv.ID, "title": mv.Title, "video_path": mv.VideoPath, "status": st,
			"has_external_en": en != "", "has_embedded_es": pr.HasEmbeddedES, "tracks": pr.Tracks, "best_en_index": pr.BestEnIndex,
		})
	}
	if anime == nil {
		anime = []map[string]any{}
	}
	if series == nil {
		series = []map[string]any{}
	}
	if movies == nil {
		movies = []map[string]any{}
	}
	libData = map[string]any{
		"anime": anime, "series": series, "movies": movies,
		"sources": cat.Sources, "catalog_errors": cat.Errors,
		"counts": map[string]int{
			"pending_anime": pAnime, "pending_series": pSeries, "pending_movies": pMovies,
			"pending_total": pAnime + pSeries + pMovies,
		},
	}
	libTS = time.Now()
	return libData
}

func invalidateLib() {
	libMu.Lock()
	libTS = time.Time{}
	libMu.Unlock()
}

func handleStatus(w http.ResponseWriter, _ *http.Request) {
	lib := getLibrary(false)
	var q int
	_ = store.DB.QueryRow("SELECT COUNT(*) FROM jobs WHERE status IN ('queued','extracting','translating')").Scan(&q)
	paused, pUntil, pReason, pIn := getPauseInfo()
	workerMu.Lock()
	st, cur, wDone, wTot, wSrc, wTr := workerState, workerItem, workerDone, workerTotal, workerLastSrc, workerLastTr
	recent := append([]translator.LinePreview{}, workerRecent...)
	workerMu.Unlock()
	wPct := 0
	if wTot > 0 {
		wPct = wDone * 100 / wTot
	}
	counts := lib["counts"].(map[string]int)
	model := store.Get("gemini_model")
	if store.Get("translation_provider") == "openai" {
		model = store.Get("openai_model")
	} else if store.Get("translation_provider") == "libretranslate" {
		model = "libretranslate"
	}
	writeJSON(w, 200, map[string]any{
		"auto_mode": store.GetBool("auto_mode"), "delete_source_after": store.GetBool("delete_source_after"),
		"daily_limit": store.GetInt("daily_limit", 40), "translated_today": translatedToday(),
		"state": st, "current_item": cur, "queue_size": q,
		"progress": map[string]any{"done": wDone, "total": wTot, "pct": wPct, "last_source": wSrc, "last_target": wTr, "recent": recent},
		"model": model, "provider": store.Get("translation_provider"), "target_lang": store.Get("target_lang"),
		"gemini_configured": store.ProviderConfigured(),
		"sources":           lib["sources"], "catalog_errors": lib["catalog_errors"],
		"paused": paused, "paused_until": pUntil, "pause_reason": pReason, "resume_in": pIn,
		"pending_anime": counts["pending_anime"], "pending_series": counts["pending_series"],
		"pending_movies": counts["pending_movies"], "pending_total": counts["pending_total"],
	})
}

func handleGetSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, store.PublicSettings())
}

func handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "JSON inválido")
		return
	}
	updates := map[string]string{}
	catChanged := false
	for k, v := range body {
		if _, ok := config.Defaults[k]; !ok || v == nil {
			continue
		}
		sv := strings.TrimSpace(fmt.Sprint(v))
		if config.SecretKeys[k] {
			if sv != "" {
				updates[k] = sv
				if k == "sonarr_api_key" || k == "radarr_api_key" {
					catChanged = true
				}
			}
			continue
		}
		if config.BoolKeys[k] {
			if strings.EqualFold(sv, "true") || sv == "1" {
				updates[k] = "true"
			} else {
				updates[k] = "false"
			}
			continue
		}
		updates[k] = sv
		if k == "catalog_backend" || k == "sonarr_url" || k == "radarr_url" || k == "sonarr_path_from" || k == "radarr_path_from" || k == "media_root" || k == "anime_path_keywords" || k == "target_lang" {
			catChanged = true
		}
	}
	if err := store.SetBulk(updates); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if catChanged {
		invalidateLib()
	}
	writeJSON(w, 200, map[string]any{"ok": true, "settings": store.PublicSettings()})
}

func handleTestConn(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(r.PathValue("kind"))
	var body struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
		Model  string `json:"model"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var res map[string]any
	var err error
	switch kind {
	case "sonarr", "radarr":
		u := strings.TrimSpace(body.URL)
		if u == "" {
			u = store.Get(kind + "_url")
		}
		k := strings.TrimSpace(body.APIKey)
		if k == "" {
			k = store.Get(kind + "_api_key")
		}
		res, err = catalog.TestArr(kind, u, k)
	case "openai", "libretranslate", "gemini":
		u := strings.TrimSpace(body.URL)
		if u == "" {
			if kind == "openai" {
				u = store.Get("openai_base_url")
			} else if kind == "libretranslate" {
				u = store.Get("libretranslate_url")
			}
		}
		k := strings.TrimSpace(body.APIKey)
		if k == "" {
			k = store.Get(kind + "_api_key")
		}
		m := strings.TrimSpace(body.Model)
		if m == "" {
			m = store.Get(kind + "_model")
		}
		res, err = translator.TestProvider(kind, u, k, m)
	default:
		writeErr(w, 404, "proveedor desconocido")
		return
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func handleListGeminiModels(w http.ResponseWriter, _ *http.Request) {
	models, err := translator.ListGeminiModels(store.Get("gemini_api_key"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"models": models, "current": store.Get("gemini_model")})
}

func handleStats(w http.ResponseWriter, r *http.Request) {
	days := 30
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d >= 7 && d <= 90 {
		days = d
	}
	start := time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	byDay := map[string]map[string]int{}
	rows, err := store.DB.Query("SELECT day, files, lines, chars, api_calls, retries FROM stats_daily WHERE day >= ? ORDER BY day", start)
	if err == nil {
		for rows.Next() {
			var d string
			var f, l, c, a, rt int
			if rows.Scan(&d, &f, &l, &c, &a, &rt) == nil {
				byDay[d] = map[string]int{"files": f, "lines": l, "chars": c, "api_calls": a, "retries": rt}
			}
		}
		_ = rows.Close()
	}
	series := make([]map[string]any, 0, days)
	for i := 0; i < days; i++ {
		d := time.Now().AddDate(0, 0, -(days - 1 - i)).Format("2006-01-02")
		v := byDay[d]
		series = append(series, map[string]any{
			"day": d, "files": v["files"], "lines": v["lines"], "chars": v["chars"], "api_calls": v["api_calls"], "retries": v["retries"],
		})
	}
	var tf, tl, tc, tm, te, ta, tr int
	_ = store.DB.QueryRow("SELECT COALESCE(SUM(files),0),COALESCE(SUM(lines),0),COALESCE(SUM(chars),0),COALESCE(SUM(movies),0),COALESCE(SUM(episodes),0),COALESCE(SUM(api_calls),0),COALESCE(SUM(retries),0) FROM stats_daily").
		Scan(&tf, &tl, &tc, &tm, &te, &ta, &tr)
	byCat := map[string]int{}
	crows, err := store.DB.Query("SELECT category, COUNT(*) FROM jobs WHERE status='done' GROUP BY category")
	if err == nil {
		for crows.Next() {
			var cat string
			var c int
			if crows.Scan(&cat, &c) == nil {
				byCat[cat] = c
			}
		}
		_ = crows.Close()
	}
	var byModel []map[string]any
	mrows, err := store.DB.Query("SELECT COALESCE(NULLIF(model,''),'legacy'), COUNT(*) FROM jobs WHERE status='done' GROUP BY 1 ORDER BY 2 DESC")
	if err == nil {
		for mrows.Next() {
			var m string
			var c int
			if mrows.Scan(&m, &c) == nil {
				byModel = append(byModel, map[string]any{"model": m, "count": c})
			}
		}
		_ = mrows.Close()
	}
	writeJSON(w, 200, map[string]any{
		"totals":      map[string]int{"files": tf, "lines": tl, "chars": tc, "movies": tm, "episodes": te, "api_calls": ta, "retries": tr},
		"today":       translatedToday(),
		"by_category": byCat,
		"by_model":    byModel,
		"series":      series,
		"days":        days,
	})
}

func handleLibrary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, getLibrary(r.URL.Query().Get("force") == "true"))
}

func handleRescan(w http.ResponseWriter, _ *http.Request) {
	lib := getLibrary(true)
	writeJSON(w, 200, map[string]any{"ok": true, "counts": lib["counts"], "sources": lib["sources"], "catalog_errors": lib["catalog_errors"]})
}

func handleMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AutoMode bool `json:"auto_mode"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	v := "false"
	if body.AutoMode {
		v = "true"
	}
	_ = store.Set("auto_mode", v)
	writeJSON(w, 200, map[string]any{"ok": true, "auto_mode": body.AutoMode})
}

func handleResume(w http.ResponseWriter, _ *http.Request) {
	_ = store.Set("paused_until", "")
	_ = store.Set("pause_reason", "")
	workerMu.Lock()
	workerState, workerItem = "Idle", ""
	workerMu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "paused": false})
}

func handleClearQueue(w http.ResponseWriter, _ *http.Request) {
	res, _ := store.DB.Exec("DELETE FROM jobs WHERE status='queued' AND extracted_path IS NULL")
	n, _ := res.RowsAffected()
	var retained int
	_ = store.DB.QueryRow("SELECT COUNT(*) FROM jobs WHERE status='queued'").Scan(&retained)
	invalidateLib()
	writeJSON(w, 200, map[string]any{"ok": true, "cleared": n, "retained": retained})
}

func enqueue(mediaType, mediaID int, category, title, videoPath string, streamIdx *int) *int64 {
	var existing int64
	err := store.DB.QueryRow("SELECT id FROM jobs WHERE media_type=? AND media_id=? AND status IN ('queued','extracting','translating')", mediaType, mediaID).Scan(&existing)
	if err == nil {
		return nil
	}
	var sVal any = nil
	if streamIdx != nil {
		sVal = *streamIdx
	}
	now := config.NowStr()
	res, err := store.DB.Exec(`INSERT INTO jobs (media_type, media_id, category, title, video_path, stream_index, status, message, created_at, updated_at, source_backend) VALUES (?,?,?,?,?,?,'queued','En cola',?,?,?)`,
		mediaType, mediaID, category, title, videoPath, sVal, now, now, store.Get("translation_provider"))
	if err != nil {
		return nil
	}
	id, _ := res.LastInsertId()
	invalidateLib()
	return &id
}

func handleTranslateEpisode(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	var body struct {
		StreamIndex *int `json:"stream_index"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	lib := getLibrary(false)
	for _, cat := range []string{"anime", "series"} {
		for _, sh := range lib[cat].([]map[string]any) {
			for _, se := range sh["seasons"].([]map[string]any) {
				for _, ep := range se["episodes"].([]map[string]any) {
					if ep["id"].(int) == id {
						idx := ep["best_en_index"].(*int)
						if body.StreamIndex != nil && !ep["has_external_en"].(bool) {
							idx = body.StreamIndex
						}
						jid := enqueue(3, id, cat, fmt.Sprintf("%s S%02dE%02d", sh["title"], se["season_number"], ep["episode_number"]), ep["video_path"].(string), idx)
						writeJSON(w, 200, map[string]any{"ok": true, "job_id": jid, "already_queued": jid == nil})
						return
					}
				}
			}
		}
	}
	writeErr(w, 404, "episodio no encontrado")
}

func handleTranslateSeason(w http.ResponseWriter, r *http.Request) {
	showID, _ := strconv.Atoi(r.PathValue("showId"))
	seasonNum, _ := strconv.Atoi(r.PathValue("seasonNum"))
	lib := getLibrary(false)
	added := 0
	for _, cat := range []string{"anime", "series"} {
		for _, sh := range lib[cat].([]map[string]any) {
			if sh["id"].(int) == showID {
				for _, se := range sh["seasons"].([]map[string]any) {
					if se["season_number"].(int) == seasonNum {
						for _, ep := range se["episodes"].([]map[string]any) {
							if ep["status"].(string) == "missing" {
								if enqueue(3, ep["id"].(int), cat, fmt.Sprintf("%s S%02dE%02d", sh["title"], seasonNum, ep["episode_number"]), ep["video_path"].(string), ep["best_en_index"].(*int)) != nil {
									added++
								}
							}
						}
						writeJSON(w, 200, map[string]any{"ok": true, "queued": added})
						return
					}
				}
			}
		}
	}
	writeErr(w, 404, "temporada no encontrada")
}

func handleTranslateShow(w http.ResponseWriter, r *http.Request) {
	showID, _ := strconv.Atoi(r.PathValue("showId"))
	lib := getLibrary(false)
	added := 0
	for _, cat := range []string{"anime", "series"} {
		for _, sh := range lib[cat].([]map[string]any) {
			if sh["id"].(int) == showID {
				for _, se := range sh["seasons"].([]map[string]any) {
					for _, ep := range se["episodes"].([]map[string]any) {
						if ep["status"].(string) == "missing" {
							if enqueue(3, ep["id"].(int), cat, fmt.Sprintf("%s S%02dE%02d", sh["title"], se["season_number"], ep["episode_number"]), ep["video_path"].(string), ep["best_en_index"].(*int)) != nil {
								added++
							}
						}
					}
				}
				writeJSON(w, 200, map[string]any{"ok": true, "queued": added})
				return
			}
		}
	}
	writeErr(w, 404, "serie no encontrada")
}

func handleTranslateMovie(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	var body struct {
		StreamIndex *int `json:"stream_index"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	lib := getLibrary(false)
	for _, mv := range lib["movies"].([]map[string]any) {
		if mv["id"].(int) == id {
			idx := mv["best_en_index"].(*int)
			if body.StreamIndex != nil && !mv["has_external_en"].(bool) {
				idx = body.StreamIndex
			}
			jid := enqueue(1, id, "movies", mv["title"].(string), mv["video_path"].(string), idx)
			writeJSON(w, 200, map[string]any{"ok": true, "job_id": jid, "already_queued": jid == nil})
			return
		}
	}
	writeErr(w, 404, "película no encontrada")
}

func handleJobs(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l >= 1 && l <= 200 {
		limit = l
	}
	rows, err := store.DB.Query("SELECT id, title, status, message, updated_at, COALESCE(model,''), duration_sec, retries FROM jobs ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var title, status, msg, upd, model string
		var dur float64
		var retries int
		if rows.Scan(&id, &title, &status, &msg, &upd, &model, &dur, &retries) == nil {
			_, err := os.Stat(filepath.Join(store.DataDir, fmt.Sprintf("ckpt-job-%d.json", id)))
			out = append(out, map[string]any{
				"id": id, "title": title, "status": status, "message": msg, "updated_at": upd,
				"model": model, "duration_sec": dur, "retries": retries, "has_checkpoint": err == nil,
			})
		}
	}
	writeJSON(w, 200, out)
}

func handleRetryJob(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	_, err := store.DB.Exec("UPDATE jobs SET status='queued', message='Reintento manual solicitado', updated_at=?, retry_after=0, transient_failures=0 WHERE id=?", config.NowStr(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	invalidateLib()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func currentTranslatorCfg() translator.Config {
	return translator.Config{
		Provider:             store.Get("translation_provider"),
		GeminiAPIKey:         store.Get("gemini_api_key"),
		GeminiModel:          store.Get("gemini_model"),
		OpenAIBaseURL:        store.Get("openai_base_url"),
		OpenAIAPIKey:         store.Get("openai_api_key"),
		OpenAIModel:          store.Get("openai_model"),
		LibreTranslateURL:    store.Get("libretranslate_url"),
		LibreTranslateAPIKey: store.Get("libretranslate_api_key"),
		TargetLang:           store.Get("target_lang"),
		MaxBatchSize:         store.GetInt("max_batch_size", 20),
		ContextBefore:        store.GetInt("ai_context_before", 3),
		ContextAfter:         store.GetInt("ai_context_after", 3),
		ContextUseTranslated: store.GetBool("ai_context_use_translated"),
		Temperature:          store.GetFloat("ai_temperature", 0.2),
		Prompt:               store.Get("ai_prompt"),
		PreserveLineBreaks:   store.GetBool("preserve_line_breaks"),
		MaxRetries:           store.GetInt("max_retries", 2),
		RetryDelay:           store.GetInt("retry_delay", 25),
		RetryMultiplier:      store.GetInt("retry_delay_multiplier", 2),
		RequestTimeout:       store.GetInt("request_timeout", 300),
	}
}

func workerLoop() {
	for {
		paused, pUntil, _, pIn := getPauseInfo()
		if paused {
			workerMu.Lock()
			workerState, workerItem = "Pausado (cuota)", fmt.Sprintf("Reanuda en %s (%s)", pIn, pUntil)
			workerMu.Unlock()
			time.Sleep(10 * time.Second)
			continue
		}
		var id int64
		var mediaType, extractedByUs, failures int
		var title, vpath string
		var streamIdx sql.NullInt64
		var extPath, srcLang sql.NullString
		err := store.DB.QueryRow(`SELECT id, media_type, title, video_path, stream_index, extracted_path, extracted_by_us, source_language, transient_failures FROM jobs WHERE status='queued' AND retry_after <= ? ORDER BY id LIMIT 1`, time.Now().Unix()).
			Scan(&id, &mediaType, &title, &vpath, &streamIdx, &extPath, &extractedByUs, &srcLang, &failures)
		if err != nil {
			workerMu.Lock()
			workerState, workerItem = "Idle", ""
			workerMu.Unlock()
			time.Sleep(3 * time.Second)
			continue
		}
		if translatedToday() >= store.GetInt("daily_limit", 40) {
			workerMu.Lock()
			workerState, workerItem = "En espera (límite diario)", "Pendientes conservados"
			workerMu.Unlock()
			time.Sleep(20 * time.Second)
			continue
		}
		processJob(id, mediaType, title, vpath, streamIdx, extPath.String, extractedByUs != 0, srcLang.String, failures)
	}
}

func processJob(id int64, mediaType int, title, vpath string, streamIdx sql.NullInt64, subPath string, byUs bool, sLang string, failures int) {
	started := time.Now()
	defer func() {
		workerMu.Lock()
		workerState, workerItem, workerDone, workerTotal, workerLastSrc, workerLastTr, workerRecent = "Idle", "", 0, 0, "", "", nil
		workerMu.Unlock()
		invalidateLib()
	}()
	cfg := currentTranslatorCfg()
	if !cfg.HasKey() {
		_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message='Falta configurar API en Configuración', updated_at=? WHERE id=?", config.NowStr(), id)
		return
	}
	workerMu.Lock()
	workerState, workerItem = "Extrayendo", title
	workerMu.Unlock()
	_, _ = store.DB.Exec("UPDATE jobs SET status='extracting', message='Preparando subtítulo…', updated_at=? WHERE id=?", config.NowStr(), id)

	if sLang == "" {
		sLang = "en"
	}
	planPath := filepath.Join(store.DataDir, fmt.Sprintf("ass-job-%d.json", id))
	if subPath == "" {
		es, en := findExternalSubs(vpath)
		if es != "" {
			_, _ = store.DB.Exec("UPDATE jobs SET status='done', message='Ya tenía subtítulo destino', updated_at=? WHERE id=?", config.NowStr(), id)
			return
		}
		subPath = en
		if subPath == "" {
			pr := cachedProbe(vpath)
			idx := -1
			if streamIdx.Valid {
				idx = int(streamIdx.Int64)
			} else if pr.BestEnIndex != nil {
				idx = *pr.BestEnIndex
			}
			var chosen *probe.Track
			for i := range pr.Tracks {
				if pr.Tracks[i].Index == idx {
					chosen = &pr.Tracks[i]
					break
				}
			}
			if chosen == nil {
				_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message='No se encontró pista válida', updated_at=? WHERE id=?", config.NowStr(), id)
				return
			}
			sLang = chosen.SourceLang
			ext := ".srt"
			if chosen.Codec == "ass" || chosen.Codec == "ssa" {
				ext = ".ass"
			}
			subPath = strings.TrimSuffix(vpath, filepath.Ext(vpath)) + "." + sLang + ext
			byUs = true
			streamIdx = sql.NullInt64{Int64: int64(idx), Valid: true}
		}
		byUsInt := 0
		if byUs {
			byUsInt = 1
		}
		_, _ = store.DB.Exec("UPDATE jobs SET extracted_path=?, extracted_by_us=?, source_language=?, stream_index=?, updated_at=? WHERE id=?", subPath, byUsInt, sLang, streamIdx, config.NowStr(), id)
	}

	isASS := strings.EqualFold(filepath.Ext(subPath), ".ass") || strings.EqualFold(filepath.Ext(subPath), ".ssa")
	if isASS {
		if _, err := os.Stat(planPath); err != nil {
			var raw string
			var err error
			if byUs {
				tmp := filepath.Join(store.DataDir, fmt.Sprintf("raw-%d.ass", id))
				if err := probe.Extract(vpath, int(streamIdx.Int64), tmp); err != nil {
					_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", err.Error(), config.NowStr(), id)
					return
				}
				raw, err = ass.ReadText(tmp)
				_ = os.Remove(tmp)
				if err != nil {
					_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", err.Error(), config.NowStr(), id)
					return
				}
				compact, plan, err := ass.PrepareASS(raw, true)
				if err != nil {
					_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", err.Error(), config.NowStr(), id)
					return
				}
				_ = ass.SavePlan(planPath, plan)
				if _, err := os.Stat(subPath); err != nil {
					_ = ass.AtomicWrite(subPath, []byte(compact))
				}
			} else {
				raw, err = ass.ReadText(subPath)
				if err == nil {
					_, plan, err2 := ass.PrepareASS(raw, false)
					if err2 == nil {
						_ = ass.SavePlan(planPath, plan)
					}
				}
			}
		}
	} else if byUs {
		if _, err := os.Stat(subPath); err != nil {
			if err := probe.Extract(vpath, int(streamIdx.Int64), subPath); err != nil {
				_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", err.Error(), config.NowStr(), id)
				return
			}
		}
	}

	srcLines := ass.CountLines(subPath)
	if srcLines < 5 {
		_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message='Pista demasiado corta', updated_at=? WHERE id=?", config.NowStr(), id)
		return
	}
	targetPath := strings.TrimSuffix(strings.TrimSuffix(subPath, filepath.Ext(subPath)), "."+sLang) + "." + cfg.TargetLang + filepath.Ext(subPath)
	_, _ = store.DB.Exec("UPDATE jobs SET status='translating', source_lines=?, model=?, message=?, updated_at=? WHERE id=?", srcLines, cfg.ActiveModel(), fmt.Sprintf("Traduciendo %d bloques…", srcLines), config.NowStr(), id)

	last := -1
	res, err := translator.TranslateFile(context.Background(), subPath, targetPath, sLang, cfg, store.DataDir, id, func(done, total int, lastSrc, lastTr string, batch []translator.LinePreview) {
		pct := 0
		if total > 0 {
			pct = done * 100 / total
		}
		workerMu.Lock()
		workerState = "Traduciendo"
		workerItem = fmt.Sprintf("%s (%d/%d · %d%%)", title, done, total, pct)
		workerDone, workerTotal = done, total
		if lastSrc != "" {
			workerLastSrc, workerLastTr = lastSrc, lastTr
		}
		if len(batch) > 0 {
			workerRecent = append(workerRecent, batch...)
			if len(workerRecent) > 20 {
				workerRecent = workerRecent[len(workerRecent)-20:]
			}
		}
		workerMu.Unlock()
		if done == total || last == -1 || done-last >= 20 {
			last = done
			_, _ = store.DB.Exec("UPDATE jobs SET message=?, updated_at=? WHERE id=?", fmt.Sprintf("Traduciendo %d/%d (%d%%) · %s", done, total, pct, cfg.ActiveModel()), config.NowStr(), id)
		}
	})
	if err != nil {
		var qe *translator.QuotaError
		if errors.As(err, &qe) {
			until := time.Now().Add(65 * time.Second)
			if qe.RetryAfter > 0 {
				until = time.Now().Add(qe.RetryAfter + 5*time.Second)
			} else if qe.IsDaily {
				la, _ := time.LoadLocation("America/Los_Angeles")
				nla := time.Now().In(la)
				until = time.Date(nla.Year(), nla.Month(), nla.Day()+1, 0, 5, 0, 0, la).In(time.Local)
			}
			_ = store.Set("paused_until", until.Format("2006-01-02T15:04:05"))
			_ = store.Set("pause_reason", qe.Message)
			_, _ = store.DB.Exec("UPDATE jobs SET status='queued', message=?, updated_at=?, retry_after=0 WHERE id=?", qe.Message+" · reanuda "+until.Format("15:04"), config.NowStr(), id)
			return
		}
		var te *translator.TemporaryError
		if errors.As(err, &te) && failures < 4 {
			delays := []int64{15, 30, 60, 120}
			d := delays[failures]
			_, _ = store.DB.Exec("UPDATE jobs SET status='queued', message=?, updated_at=?, retry_after=?, transient_failures=? WHERE id=?",
				fmt.Sprintf("%s · reintento %d/4 en %ds", te.Message, failures+1, d), config.NowStr(), time.Now().Unix()+d, failures+1, id)
			return
		}
		_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", err.Error(), config.NowStr(), id)
		return
	}

	targetLines := 0
	msg := ""
	if isASS {
		var signs int
		targetLines, signs, err = ass.FinalizeASS(subPath, targetPath, planPath)
		if err != nil {
			_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", err.Error(), config.NowStr(), id)
			return
		}
		if signs > 0 {
			msg = fmt.Sprintf("Listo (ASS · %d bloques traducidos · %d carteles restaurados)", srcLines, signs)
		} else {
			msg = fmt.Sprintf("Listo (ASS · %d bloques traducidos)", srcLines)
		}
	} else {
		targetLines = ass.CountLines(targetPath)
		if targetLines != srcLines {
			_, _ = store.DB.Exec("UPDATE jobs SET status='failed', message=?, updated_at=? WHERE id=?", fmt.Sprintf("Subtítulo incompleto (%d/%d)", targetLines, srcLines), config.NowStr(), id)
			return
		}
		ass.CleanArtifacts(targetPath)
		msg = fmt.Sprintf("Listo (%d/%d eventos)", targetLines, srcLines)
	}

	dur := time.Since(started).Seconds()
	today := config.TodayStr()
	isMov, isEp := 0, 1
	if mediaType == 1 {
		isMov, isEp = 1, 0
	}
	_, _ = store.DB.Exec(`UPDATE jobs SET status='done', target_path=?, target_lines=?, message=?, updated_at=?, retry_after=0, transient_failures=0, model=?, chars_translated=?, duration_sec=?, batches=?, retries=?, source_backend=? WHERE id=?`,
		targetPath, targetLines, msg, config.NowStr(), res.Model, res.CharsTranslated, dur, res.Batches, res.Retries, cfg.Provider, id)
	_, _ = store.DB.Exec(`INSERT INTO daily_stats (day, count) VALUES (?,1) ON CONFLICT(day) DO UPDATE SET count=count+1`, today)
	_, _ = store.DB.Exec(`INSERT INTO stats_daily (day, files, lines, chars, movies, episodes, api_calls, retries) VALUES (?,1,?,?,?,?,?,?)
		ON CONFLICT(day) DO UPDATE SET files=files+1, lines=lines+excluded.lines, chars=chars+excluded.chars, movies=movies+excluded.movies, episodes=episodes+excluded.episodes, api_calls=api_calls+excluded.api_calls, retries=retries+excluded.retries`,
		today, res.TotalLines, res.CharsTranslated, isMov, isEp, res.APICalls, res.Retries)

	if byUs && store.GetBool("delete_source_after") {
		_ = os.Remove(subPath)
	}
	_ = os.Remove(planPath)
}

func autoLoop() {
	time.Sleep(20 * time.Second)
	for {
		if store.GetBool("auto_mode") && store.ProviderConfigured() {
			rem := store.GetInt("daily_limit", 40) - translatedToday()
			if rem > 0 {
				lib := getLibrary(true)
				added := 0
				for _, cat := range []string{"anime", "series"} {
					for _, sh := range lib[cat].([]map[string]any) {
						for _, se := range sh["seasons"].([]map[string]any) {
							for _, ep := range se["episodes"].([]map[string]any) {
								if added >= rem {
									break
								}
								if ep["status"].(string) == "missing" {
									if enqueue(3, ep["id"].(int), cat, fmt.Sprintf("%s S%02dE%02d", sh["title"], se["season_number"], ep["episode_number"]), ep["video_path"].(string), ep["best_en_index"].(*int)) != nil {
										added++
									}
								}
							}
						}
					}
				}
				for _, mv := range lib["movies"].([]map[string]any) {
					if added >= rem {
						break
					}
					if mv["status"].(string) == "missing" {
						if enqueue(1, mv["id"].(int), "movies", mv["title"].(string), mv["video_path"].(string), mv["best_en_index"].(*int)) != nil {
							added++
						}
					}
				}
			}
		}
		time.Sleep(30 * time.Minute)
	}
}
