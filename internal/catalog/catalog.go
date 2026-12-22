package catalog

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	VideoExts = map[string]bool{".mkv": true, ".mp4": true, ".avi": true, ".m4v": true, ".webm": true}
	EpisodeRe = regexp.MustCompile(`[Ss](\d{1,2})[Ee](\d{1,3})`)
)

type EpisodeItem struct {
	ID            int    `json:"id"`
	EpisodeNumber int    `json:"episode_number"`
	Title         string `json:"title"`
	VideoPath     string `json:"video_path"`
}

type SeasonItem struct {
	ID           int           `json:"id"`
	SeasonNumber int           `json:"season_number"`
	Episodes     []EpisodeItem `json:"episodes"`
}

type ShowItem struct {
	ID       int          `json:"id"`
	Title    string       `json:"title"`
	Category string       `json:"category"`
	Path     string       `json:"path"`
	Seasons  []SeasonItem `json:"seasons"`
}

type MovieItem struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	VideoPath string `json:"video_path"`
}

type Result struct {
	Shows   []ShowItem        `json:"shows"`
	Movies  []MovieItem       `json:"movies"`
	Sources map[string]string `json:"sources"`
	Errors  []string          `json:"errors"`
}

func normURL(u string) string {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "http://" + u
	}
	return u
}

func mapPath(remote, from, mediaRoot string) string {
	p := strings.ReplaceAll(remote, `\`, "/")
	src := strings.TrimRight(strings.ReplaceAll(from, `\`, "/"), "/")
	dst := strings.TrimRight(strings.ReplaceAll(mediaRoot, `\`, "/"), "/")
	if src != "" && strings.HasPrefix(p, src) {
		rel := strings.TrimLeft(p[len(src):], "/")
		if rel == "" {
			return dst
		}
		return dst + "/" + rel
	}
	return p
}

func isAnime(path, keywords, seriesType string) bool {
	if strings.EqualFold(seriesType, "anime") {
		return true
	}
	low := strings.ToLower(path)
	for _, kw := range strings.Split(keywords, ",") {
		kw = strings.TrimSpace(strings.ToLower(kw))
		if kw != "" && strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func stableID(s string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return int(h.Sum32() & 0x7fffffff)
}

func getJSON(url, apiKey string, out any) error {
	cli := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", apiKey)
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func TestArr(kind, rawURL, apiKey string) (map[string]any, error) {
	base := normURL(rawURL)
	if base == "" || apiKey == "" {
		return nil, fmt.Errorf("falta URL o API key de %s", kind)
	}
	var info struct {
		AppName string `json:"appName"`
		Version string `json:"version"`
	}
	if err := getJSON(base+"/api/v3/system/status", apiKey, &info); err != nil {
		return nil, err
	}
	if info.AppName == "" {
		info.AppName = kind
	}
	return map[string]any{"ok": true, "app": info.AppName, "version": info.Version}, nil
}

func fetchSonarr(rawURL, apiKey, pathFrom, mediaRoot, animeKW string) ([]ShowItem, error) {
	base := normURL(rawURL)
	var seriesList []struct {
		ID         int    `json:"id"`
		Title      string `json:"title"`
		Path       string `json:"path"`
		SeriesType string `json:"seriesType"`
	}
	if err := getJSON(base+"/api/v3/series", apiKey, &seriesList); err != nil {
		return nil, err
	}
	var shows []ShowItem
	for _, sh := range seriesList {
		mappedPath := mapPath(sh.Path, pathFrom, mediaRoot)
		cat := "series"
		if isAnime(mappedPath, animeKW, sh.SeriesType) {
			cat = "anime"
		}
		var eps []struct {
			ID            int    `json:"id"`
			SeasonNumber  int    `json:"seasonNumber"`
			EpisodeNumber int    `json:"episodeNumber"`
			Title         string `json:"title"`
			HasFile       bool   `json:"hasFile"`
			EpisodeFileID int    `json:"episodeFileId"`
		}
		var files []struct {
			ID           int    `json:"id"`
			Path         string `json:"path"`
			RelativePath string `json:"relativePath"`
		}
		if err := getJSON(fmt.Sprintf("%s/api/v3/episode?seriesId=%d", base, sh.ID), apiKey, &eps); err != nil {
			continue
		}
		if err := getJSON(fmt.Sprintf("%s/api/v3/episodefile?seriesId=%d", base, sh.ID), apiKey, &files); err != nil {
			continue
		}
		fmap := map[int]string{}
		for _, f := range files {
			p := f.Path
			if p != "" {
				p = mapPath(p, pathFrom, mediaRoot)
			} else if f.RelativePath != "" {
				p = mappedPath + "/" + strings.TrimLeft(f.RelativePath, "/")
			}
			fmap[f.ID] = p
		}
		smap := map[int][]EpisodeItem{}
		for _, ep := range eps {
			if !ep.HasFile {
				continue
			}
			vp := fmap[ep.EpisodeFileID]
			if vp == "" {
				continue
			}
			if _, err := os.Stat(vp); err != nil {
				continue
			}
			t := ep.Title
			if t == "" {
				t = fmt.Sprintf("Episode %d", ep.EpisodeNumber)
			}
			smap[ep.SeasonNumber] = append(smap[ep.SeasonNumber], EpisodeItem{
				ID: ep.ID, EpisodeNumber: ep.EpisodeNumber, Title: t, VideoPath: vp,
			})
		}
		if len(smap) == 0 {
			continue
		}
		var snums []int
		for sn := range smap {
			snums = append(snums, sn)
		}
		sort.Ints(snums)
		var seasons []SeasonItem
		for _, sn := range snums {
			list := smap[sn]
			sort.Slice(list, func(i, j int) bool { return list[i].EpisodeNumber < list[j].EpisodeNumber })
			seasons = append(seasons, SeasonItem{ID: sh.ID*1000 + sn, SeasonNumber: sn, Episodes: list})
		}
		shows = append(shows, ShowItem{ID: sh.ID, Title: sh.Title, Category: cat, Path: mappedPath, Seasons: seasons})
	}
	sort.Slice(shows, func(i, j int) bool { return strings.ToLower(shows[i].Title) < strings.ToLower(shows[j].Title) })
	return shows, nil
}

func fetchRadarr(rawURL, apiKey, pathFrom, mediaRoot string) ([]MovieItem, error) {
	base := normURL(rawURL)
	var list []struct {
		ID        int    `json:"id"`
		Title     string `json:"title"`
		Path      string `json:"path"`
		HasFile   bool   `json:"hasFile"`
		MovieFile struct {
			Path         string `json:"path"`
			RelativePath string `json:"relativePath"`
		} `json:"movieFile"`
	}
	if err := getJSON(base+"/api/v3/movie", apiKey, &list); err != nil {
		return nil, err
	}
	var movies []MovieItem
	for _, mv := range list {
		if !mv.HasFile {
			continue
		}
		vp := mv.MovieFile.Path
		if vp != "" {
			vp = mapPath(vp, pathFrom, mediaRoot)
		} else if mv.MovieFile.RelativePath != "" {
			vp = mapPath(mv.Path, pathFrom, mediaRoot) + "/" + strings.TrimLeft(mv.MovieFile.RelativePath, "/")
		}
		if vp == "" {
			continue
		}
		if _, err := os.Stat(vp); err != nil {
			continue
		}
		movies = append(movies, MovieItem{ID: mv.ID, Title: mv.Title, VideoPath: vp})
	}
	sort.Slice(movies, func(i, j int) bool { return strings.ToLower(movies[i].Title) < strings.ToLower(movies[j].Title) })
	return movies, nil
}

func scanShowsFS(base, cat string) []ShowItem {
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var shows []ShowItem
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		showDir := filepath.Join(base, e.Name())
		smap := map[int][]EpisodeItem{}
		_ = filepath.WalkDir(showDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "._") {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if !VideoExts[ext] {
				return nil
			}
			stem := strings.TrimSuffix(d.Name(), filepath.Ext(d.Name()))
			m := EpisodeRe.FindStringSubmatch(stem)
			if m == nil {
				return nil
			}
			var sn, en int
			_, _ = fmt.Sscanf(m[1], "%d", &sn)
			_, _ = fmt.Sscanf(m[2], "%d", &en)
			smap[sn] = append(smap[sn], EpisodeItem{ID: stableID(p), EpisodeNumber: en, Title: stem, VideoPath: p})
			return nil
		})
		if len(smap) == 0 {
			continue
		}
		var snums []int
		for sn := range smap {
			snums = append(snums, sn)
		}
		sort.Ints(snums)
		var seasons []SeasonItem
		for _, sn := range snums {
			eps := smap[sn]
			sort.Slice(eps, func(i, j int) bool { return eps[i].EpisodeNumber < eps[j].EpisodeNumber })
			seasons = append(seasons, SeasonItem{ID: stableID(fmt.Sprintf("%s:S%d", showDir, sn)), SeasonNumber: sn, Episodes: eps})
		}
		shows = append(shows, ShowItem{ID: stableID(showDir), Title: e.Name(), Category: cat, Path: showDir, Seasons: seasons})
	}
	return shows
}

func scanMoviesFS(base string) []MovieItem {
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var movies []MovieItem
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(base, e.Name())
		if !e.IsDir() {
			if VideoExts[strings.ToLower(filepath.Ext(e.Name()))] {
				movies = append(movies, MovieItem{ID: stableID(full), Title: strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())), VideoPath: full})
			}
			continue
		}
		var best string
		var bestSize int64
		_ = filepath.WalkDir(full, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "._") {
				return nil
			}
			if VideoExts[strings.ToLower(filepath.Ext(d.Name()))] {
				if info, err := d.Info(); err == nil && info.Size() > bestSize {
					bestSize = info.Size()
					best = p
				}
			}
			return nil
		})
		if best != "" {
			movies = append(movies, MovieItem{ID: stableID(best), Title: e.Name(), VideoPath: best})
		}
	}
	return movies
}

func Load(backend, mediaRoot, animeKW, sonarrURL, sonarrKey, sonarrFrom, radarrURL, radarrKey, radarrFrom string) Result {
	res := Result{Sources: map[string]string{"shows": "none", "movies": "none"}}
	backend = strings.ToLower(backend)

	useSonarr := (backend == "auto" || backend == "arr") && sonarrURL != "" && sonarrKey != ""
	useRadarr := (backend == "auto" || backend == "arr") && radarrURL != "" && radarrKey != ""

	if useSonarr {
		shows, err := fetchSonarr(sonarrURL, sonarrKey, sonarrFrom, mediaRoot, animeKW)
		if err != nil {
			res.Errors = append(res.Errors, "Sonarr: "+err.Error())
			if backend == "auto" {
				res.Shows = append(scanShowsFS(filepath.Join(mediaRoot, "anime"), "anime"), scanShowsFS(filepath.Join(mediaRoot, "series"), "series")...)
				res.Sources["shows"] = "filesystem (fallback)"
			}
		} else {
			res.Shows = shows
			res.Sources["shows"] = "sonarr"
		}
	} else if backend == "auto" || backend == "fs" {
		res.Shows = append(scanShowsFS(filepath.Join(mediaRoot, "anime"), "anime"), scanShowsFS(filepath.Join(mediaRoot, "series"), "series")...)
		res.Sources["shows"] = "filesystem"
	}

	if useRadarr {
		movies, err := fetchRadarr(radarrURL, radarrKey, radarrFrom, mediaRoot)
		if err != nil {
			res.Errors = append(res.Errors, "Radarr: "+err.Error())
			if backend == "auto" {
				res.Movies = scanMoviesFS(filepath.Join(mediaRoot, "movies"))
				res.Sources["movies"] = "filesystem (fallback)"
			}
		} else {
			res.Movies = movies
			res.Sources["movies"] = "radarr"
		}
	} else if backend == "auto" || backend == "fs" {
		res.Movies = scanMoviesFS(filepath.Join(mediaRoot, "movies"))
		res.Sources["movies"] = "filesystem"
	}

	return res
}
