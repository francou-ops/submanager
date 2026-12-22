package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ffmpegMu     sync.Mutex
	textCodecs   = map[string]bool{"ass": true, "ssa": true, "subrip": true, "srt": true, "webvtt": true, "mov_text": true}
	langMap      = map[string]string{"eng": "en", "en": "en", "en-us": "en", "en-gb": "en", "por": "pt", "pt": "pt", "pt-br": "pt", "fre": "fr", "fra": "fr", "fr": "fr", "ita": "it", "it": "it", "jpn": "ja", "ja": "ja", "ger": "de", "deu": "de", "de": "de"}
	langPriority = map[string]int{"en": 500, "pt": 300, "fr": 220, "it": 220, "ja": 180, "de": 120}
	badTitleRe   = regexp.MustCompile(`(?i)\b(sign|signs|song|songs|s&s|forced|commentary|karaoke|lyric|lyrics|op/ed|oped|credit|credits|title)\b`)
	penaltyRe    = regexp.MustCompile(`(?i)\b(dub|dubtitle|sdh|cc|hearing|impaired)\b`)
	goodTitleRe  = regexp.MustCompile(`(?i)\b(full|dialogue|dialog|japanese|jap|main|complete|honorific|normal|standard)\b`)
	signStyleRe  = regexp.MustCompile(`(?i)(sign|song|op|ed|romaji|kanji|kara|lyric|title|credit|note|caption)`)
	signTagRe    = regexp.MustCompile(`(?i)\\(pos|move|org|clip|iclip|an8|fad|k|kf|ko)\b`)
	vecDrawRe    = regexp.MustCompile(`(?i)\\p[1-9]\b`)
	assTagStrip  = regexp.MustCompile(`\{[^}]*\}`)
	srtTimeRe    = regexp.MustCompile(`^\d{2}:\d{2}:\d{2},\d{3}\s+-->`)
	nonWordRe    = regexp.MustCompile(`[^a-záéíóúñçãõâêîôûàèìòùäöüß]+`)
)

type Track struct {
	Index         int    `json:"index"`
	Codec         string `json:"codec"`
	Lang          string `json:"lang"`
	SourceLang    string `json:"source_lang"`
	Title         string `json:"title"`
	Default       bool   `json:"default"`
	Forced        bool   `json:"forced"`
	Comment       bool   `json:"comment"`
	Frames        int    `json:"frames"`
	DialogueLines *int   `json:"dialogue_lines"`
	Score         int    `json:"score"`
}

type Result struct {
	Tracks        []Track `json:"tracks"`
	HasEmbeddedES bool    `json:"has_embedded_es"`
	BestEnIndex   *int    `json:"best_en_index"`
}

func TrackSourceLang(lang, title string) string {
	l := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(lang)), "_", "-")
	tl := strings.ToLower(title)
	if (l == "und" || l == "jpn" || l == "ja") && (strings.Contains(tl, "english") || strings.Contains(tl, "full") || strings.Contains(tl, "dialogue")) {
		return "en"
	}
	if mapped, ok := langMap[l]; ok {
		return mapped
	}
	if l == "" || l == "und" {
		return "en"
	}
	if len(l) >= 2 {
		return l[:2]
	}
	return "en"
}

func scoreTrack(t Track) int {
	score := langPriority[t.SourceLang]
	if score == 0 {
		score = 80
	}
	switch strings.ToLower(t.Codec) {
	case "ass", "ssa":
		score += 15
	case "subrip", "srt":
		score += 12
	}
	if t.Comment {
		score -= 1500
	}
	if t.DialogueLines != nil {
		if *t.DialogueLines >= 150 {
			score += 400
			if t.Forced {
				score -= 100
			}
		} else if *t.DialogueLines < 80 {
			score -= 1500
		}
	} else {
		if t.Forced {
			score -= 1000
		}
		if t.Title != "" && badTitleRe.MatchString(t.Title) {
			score -= 1000
		}
		if t.Frames >= 180 {
			score += 150
		} else if t.Frames > 0 && t.Frames < 90 {
			score -= 400
		}
	}
	if t.Title != "" && penaltyRe.MatchString(t.Title) {
		score -= 200
	}
	if t.Title != "" && goodTitleRe.MatchString(t.Title) {
		score += 120
	}
	if t.Default && !t.Forced {
		score += 30
	}
	return score
}

func Probe(videoPath, targetLang string) Result {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "s",
		"-show_entries", "stream=index,codec_name:stream_disposition=default,forced,comment:stream_tags=language,title,NUMBER_OF_FRAMES,NUMBER_OF_FRAMES-eng",
		"-of", "json", videoPath)
	out, err := cmd.Output()
	if err != nil {
		return Result{Tracks: []Track{}}
	}
	var parsed struct {
		Streams []struct {
			Index       int               `json:"index"`
			CodecName   string            `json:"codec_name"`
			Tags        map[string]string `json:"tags"`
			Disposition map[string]int    `json:"disposition"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return Result{Tracks: []Track{}}
	}
	prefix := strings.Split(strings.ToLower(targetLang), "-")[0]
	targetSet := map[string]bool{prefix: true}
	if prefix == "es" {
		targetSet = map[string]bool{"spa": true, "es": true, "es-mx": true, "es-419": true, "es-es": true, "spl": true}
	}
	res := Result{Tracks: []Track{}}
	for _, s := range parsed.Streams {
		codec := strings.ToLower(s.CodecName)
		lang := strings.ToLower(firstNonEmpty(s.Tags["language"], s.Tags["LANGUAGE"], "und"))
		title := firstNonEmpty(s.Tags["title"], s.Tags["TITLE"], "")
		frames, _ := strconv.Atoi(strings.TrimSpace(firstNonEmpty(s.Tags["NUMBER_OF_FRAMES"], s.Tags["NUMBER_OF_FRAMES-eng"], "0")))
		forced := s.Disposition["forced"] != 0
		if targetSet[lang] && !forced {
			res.HasEmbeddedES = true
			continue
		}
		if !textCodecs[codec] {
			continue
		}
		t := Track{
			Index:      s.Index,
			Codec:      codec,
			Lang:       lang,
			SourceLang: TrackSourceLang(lang, title),
			Title:      title,
			Default:    s.Disposition["default"] != 0,
			Forced:     forced,
			Comment:    s.Disposition["comment"] != 0,
			Frames:     frames,
		}
		t.Score = scoreTrack(t)
		res.Tracks = append(res.Tracks, t)
	}
	sort.Slice(res.Tracks, func(i, j int) bool {
		if res.Tracks[i].Score != res.Tracks[j].Score {
			return res.Tracks[i].Score > res.Tracks[j].Score
		}
		if res.Tracks[i].Frames != res.Tracks[j].Frames {
			return res.Tracks[i].Frames > res.Tracks[j].Frames
		}
		return res.Tracks[i].Index < res.Tracks[j].Index
	})

	// If no clear winner (e.g. mistyped fansub titles or non-EN tracks), inspect actual dialogue lines in memory.
	if len(res.Tracks) > 0 && (res.Tracks[0].Score < 100 || res.Tracks[0].SourceLang != "en") {
		for i := range res.Tracks {
			if res.Tracks[i].Comment {
				continue
			}
			lines, detLang := inspectTrackContent(videoPath, res.Tracks[i].Index, res.Tracks[i].Codec, res.Tracks[i].SourceLang)
			if lines != nil {
				res.Tracks[i].DialogueLines = lines
			}
			if detLang != "" {
				res.Tracks[i].SourceLang = TrackSourceLang(detLang, res.Tracks[i].Title)
			}
			res.Tracks[i].Score = scoreTrack(res.Tracks[i])
		}
		sort.Slice(res.Tracks, func(i, j int) bool {
			if res.Tracks[i].Score != res.Tracks[j].Score {
				return res.Tracks[i].Score > res.Tracks[j].Score
			}
			di, dj := 0, 0
			if res.Tracks[i].DialogueLines != nil {
				di = *res.Tracks[i].DialogueLines
			}
			if res.Tracks[j].DialogueLines != nil {
				dj = *res.Tracks[j].DialogueLines
			}
			if di != dj {
				return di > dj
			}
			return res.Tracks[i].Index < res.Tracks[j].Index
		})
	}

	if len(res.Tracks) > 0 && res.Tracks[0].Score > 0 {
		idx := res.Tracks[0].Index
		res.BestEnIndex = &idx
	}
	return res
}

func detectTextLanguage(sample, fallback string) string {
	if sample == "" {
		return fallback
	}
	kana := 0
	for _, r := range sample {
		if r >= 0x3040 && r <= 0x30ff {
			kana++
		}
	}
	if kana >= 15 {
		return "ja"
	}
	low := " " + nonWordRe.ReplaceAllString(strings.ToLower(sample), " ") + " "
	words := map[string][]string{
		"en": {" the ", " you ", " that ", " what ", " this ", " is ", " are ", " have ", " not "},
		"pt": {" você ", " não ", " está ", " para ", " isso ", " com ", " uma ", " mais ", " aqui "},
		"fr": {" vous ", " pas ", " est ", " que ", " les ", " des ", " une ", " dans ", " pour "},
		"it": {" che ", " non ", " sono ", " per ", " questo ", " una ", " cosa ", " sei "},
		"de": {" ich ", " nicht ", " das ", " ist ", " und ", " sie ", " ein ", " was "},
	}
	bestLang, bestScore := fallback, 0
	for lang, list := range words {
		score := 0
		for _, w := range list {
			score += strings.Count(low, w)
		}
		if score > bestScore {
			bestScore = score
			bestLang = lang
		}
	}
	if bestScore >= 8 {
		return bestLang
	}
	return fallback
}

func inspectTrackContent(videoPath string, streamIndex int, codec, fallbackLang string) (*int, string) {
	fmtName := "srt"
	if codec == "ass" || codec == "ssa" {
		fmtName = "ass"
	}
	ffmpegMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", videoPath,
		"-map", fmt.Sprintf("0:%d", streamIndex), "-f", fmtName, "pipe:1")
	out, err := cmd.Output()
	cancel()
	ffmpegMu.Unlock()
	if err != nil {
		return nil, fallbackLang
	}
	lines := strings.Split(string(out), "\n")
	count := 0
	var sample []string
	if fmtName == "ass" {
		for _, ln := range lines {
			if !strings.HasPrefix(ln, "Dialogue:") {
				continue
			}
			parts := strings.SplitN(strings.TrimRight(ln, "\r\n"), ",", 10)
			if len(parts) < 10 {
				continue
			}
			style, rawTxt := parts[3], parts[9]
			if signStyleRe.MatchString(style) || signTagRe.MatchString(rawTxt) || vecDrawRe.MatchString(rawTxt) {
				continue
			}
			clean := strings.TrimSpace(strings.ReplaceAll(assTagStrip.ReplaceAllString(rawTxt, ""), `\N`, " "))
			if len(clean) >= 2 {
				count++
				if len(sample) < 60 {
					sample = append(sample, clean)
				}
			}
		}
	} else {
		for _, ln := range lines {
			t := strings.TrimSpace(ln)
			if srtTimeRe.MatchString(t) {
				count++
			} else if t != "" && len(sample) < 60 {
				if _, numErr := strconv.Atoi(t); numErr != nil {
					sample = append(sample, t)
				}
			}
		}
	}
	det := detectTextLanguage(strings.Join(sample, " "), fallbackLang)
	return &count, det
}

func Extract(videoPath string, streamIndex int, outPath string) error {
	ffmpegMu.Lock()
	defer ffmpegMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ionice", "-c", "3", "nice", "-n", "19", "ffmpeg", "-nostdin", "-y",
		"-v", "error", "-i", videoPath, "-map", fmt.Sprintf("0:%d", streamIndex), "-c:s", "copy", outPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 180 {
			msg = msg[:180]
		}
		return fmt.Errorf("ffmpeg: %s", msg)
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
