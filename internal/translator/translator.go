package translator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/francou-ops/submanager/internal/ass"
)

const geminiBase = "https://generativelanguage.googleapis.com/v1beta/models"

type Config struct {
	Provider             string // gemini | openai | libretranslate
	GeminiAPIKey         string
	GeminiModel          string
	OpenAIBaseURL        string
	OpenAIAPIKey         string
	OpenAIModel          string
	LibreTranslateURL    string
	LibreTranslateAPIKey string
	TargetLang           string
	MaxBatchSize         int
	ContextBefore        int
	ContextAfter         int
	ContextUseTranslated bool
	Temperature          float64
	Prompt               string
	PreserveLineBreaks   bool
	MaxRetries           int
	RetryDelay           int
	RetryMultiplier      int
	RequestTimeout       int
}

type Result struct {
	TotalLines      int
	CharsTranslated int
	Model           string
	APICalls        int
	Retries         int
	Batches         int
}

type LinePreview struct {
	ID     int    `json:"id"`
	Source string `json:"source"`
	Target string `json:"target"`
}

type QuotaError struct {
	Message    string
	IsDaily    bool
	RetryAfter time.Duration
}

func (e *QuotaError) Error() string { return e.Message }

type TemporaryError struct{ Message string }

func (e *TemporaryError) Error() string { return e.Message }

type FormatError struct{ Message string }

func (e *FormatError) Error() string { return e.Message }

type batchItem struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

var retryDelayRe = regexp.MustCompile(`(?i)"retryDelay"\s*:\s*"([\d.]+)s"`)
var dailyQuotaRe = regexp.MustCompile(`(?i)PerDay|per day|daily`)

func (c Config) ActiveModel() string {
	switch strings.ToLower(c.Provider) {
	case "openai":
		return c.OpenAIModel
	case "libretranslate":
		return "libretranslate"
	default:
		return c.GeminiModel
	}
}

func (c Config) HasKey() bool {
	switch strings.ToLower(c.Provider) {
	case "openai":
		return c.OpenAIBaseURL != "" && c.OpenAIAPIKey != ""
	case "libretranslate":
		return c.LibreTranslateURL != ""
	default:
		return c.GeminiAPIKey != ""
	}
}

func parseQuotaError(status int, body string, hdr http.Header) *QuotaError {
	if status != 429 && !strings.Contains(body, "RESOURCE_EXHAUSTED") {
		return nil
	}
	var wait time.Duration
	if ra := hdr.Get("Retry-After"); ra != "" {
		if f, err := strconv.ParseFloat(ra, 64); err == nil {
			wait = time.Duration(f * float64(time.Second))
		}
	}
	if wait == 0 {
		if m := retryDelayRe.FindStringSubmatch(body); m != nil {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil {
				wait = time.Duration(f * float64(time.Second))
			}
		}
	}
	isDaily := dailyQuotaRe.MatchString(body)
	msg := "Límite por minuto alcanzado"
	if isDaily {
		msg = "Límite diario de cuota confirmado"
	}
	return &QuotaError{Message: msg, IsDaily: isDaily, RetryAfter: wait}
}

func extractJSONArray(text string) ([]batchItem, error) {
	raw := strings.TrimSpace(text)
	if strings.HasPrefix(raw, "```") {
		raw = regexp.MustCompile(`(?i)^\x60\x60\x60(?:json)?\s*`).ReplaceAllString(raw, "")
		raw = regexp.MustCompile(`\s*\x60\x60\x60$`).ReplaceAllString(raw, "")
	}
	var items []batchItem
	if err := json.Unmarshal([]byte(raw), &items); err == nil {
		return items, nil
	}
	start := strings.Index(raw, "[")
	end := strings.LastIndex(raw, "]")
	if start == -1 || end <= start {
		return nil, &FormatError{Message: "respuesta JSON inválida o truncada"}
	}
	if err := json.Unmarshal([]byte(raw[start:end+1]), &items); err != nil {
		return nil, &FormatError{Message: "JSON truncado: " + err.Error()}
	}
	return items, nil
}

func buildUserMessage(ctxBefore []string, items []batchItem, ctxAfter []string) string {
	var b strings.Builder
	if len(ctxBefore) > 0 {
		b.WriteString("CONTEXT BEFORE (reference only, do NOT translate):\n")
		for _, ln := range ctxBefore {
			b.WriteString("- " + ln + "\n")
		}
		b.WriteString("\n")
	}
	jb, _ := json.Marshal(items)
	b.WriteString("ITEMS TO TRANSLATE (return a JSON array with matching id and translated text):\n")
	b.Write(jb)
	if len(ctxAfter) > 0 {
		b.WriteString("\n\nCONTEXT AFTER (reference only, do NOT translate):\n")
		for _, ln := range ctxAfter {
			b.WriteString("- " + ln + "\n")
		}
	}
	return b.String()
}

func checkpointPath(dataDir string, jobID int64) string {
	return filepath.Join(dataDir, fmt.Sprintf("ckpt-job-%d.json", jobID))
}

func LoadCheckpoint(dataDir string, jobID int64, sourceSHA string) map[int]string {
	out := map[int]string{}
	b, err := os.ReadFile(checkpointPath(dataDir, jobID))
	if err != nil {
		return out
	}
	var data struct {
		SourceSHA    string            `json:"source_sha"`
		Translations map[string]string `json:"translations"`
	}
	if err := json.Unmarshal(b, &data); err != nil || data.SourceSHA != sourceSHA {
		return out
	}
	for k, v := range data.Translations {
		if id, err := strconv.Atoi(k); err == nil {
			out[id] = v
		}
	}
	return out
}

func SaveCheckpoint(dataDir string, jobID int64, sourceSHA string, tr map[int]string) {
	m := make(map[string]string, len(tr))
	for k, v := range tr {
		m[strconv.Itoa(k)] = v
	}
	b, err := json.Marshal(map[string]any{"source_sha": sourceSHA, "translations": m})
	if err == nil {
		_ = ass.AtomicWrite(checkpointPath(dataDir, jobID), b)
	}
}

func ClearCheckpoint(dataDir string, jobID int64) {
	_ = os.Remove(checkpointPath(dataDir, jobID))
}

func callJSONBatch(ctx context.Context, cli *http.Client, cfg Config, sysPrompt, userMsg string, items []batchItem, stats *Result) ([]batchItem, error) {
	provider := strings.ToLower(cfg.Provider)
	if provider == "libretranslate" {
		return callLibreTranslate(ctx, cli, cfg, items, stats)
	}
	var url string
	var body any
	headers := map[string]string{"Content-Type": "application/json"}

	if provider == "openai" {
		url = strings.TrimRight(cfg.OpenAIBaseURL, "/") + "/chat/completions"
		headers["Authorization"] = "Bearer " + cfg.OpenAIAPIKey
		body = map[string]any{
			"model":       cfg.OpenAIModel,
			"temperature": cfg.Temperature,
			"messages": []map[string]string{
				{"role": "system", "content": sysPrompt},
				{"role": "user", "content": userMsg},
			},
		}
	} else {
		url = fmt.Sprintf("%s/%s:generateContent", geminiBase, cfg.GeminiModel)
		headers["x-goog-api-key"] = cfg.GeminiAPIKey
		body = map[string]any{
			"systemInstruction": map[string]any{"parts": []map[string]string{{"text": sysPrompt}}},
			"contents":          []map[string]any{{"role": "user", "parts": []map[string]string{{"text": userMsg}}}},
			"generationConfig": map[string]any{
				"temperature":      cfg.Temperature,
				"responseMimeType": "application/json",
				"responseSchema": map[string]any{
					"type": "ARRAY",
					"items": map[string]any{
						"type": "OBJECT",
						"properties": map[string]any{
							"id":   map[string]string{"type": "INTEGER"},
							"text": map[string]string{"type": "STRING"},
						},
						"required": []string{"id", "text"},
					},
				},
			},
		}
	}
	payloadBytes, _ := json.Marshal(body)
	attempt := 0
	for {
		stats.APICalls++
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payloadBytes))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := cli.Do(req)
		if err != nil {
			if attempt < cfg.MaxRetries {
				wait := time.Duration(cfg.RetryDelay*powInt(cfg.RetryMultiplier, attempt)) * time.Second
				attempt++
				stats.Retries++
				sleepCtx(ctx, wait)
				continue
			}
			return nil, &TemporaryError{Message: "error de red: " + err.Error()}
		}
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		respText := string(respBytes)

		if qe := parseQuotaError(resp.StatusCode, respText, resp.Header); qe != nil {
			return nil, qe
		}
		if resp.StatusCode == 408 || resp.StatusCode == 425 || resp.StatusCode == 500 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
			if attempt < cfg.MaxRetries {
				wait := time.Duration(cfg.RetryDelay*powInt(cfg.RetryMultiplier, attempt)) * time.Second
				if wait > 120*time.Second {
					wait = 120 * time.Second
				}
				attempt++
				stats.Retries++
				sleepCtx(ctx, wait)
				continue
			}
			return nil, &TemporaryError{Message: fmt.Sprintf("HTTP %d tras %d intentos", resp.StatusCode, cfg.MaxRetries+1)}
		}
		if resp.StatusCode >= 400 {
			msg := respText
			if len(msg) > 180 {
				msg = msg[:180]
			}
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}

		if provider == "openai" {
			var oa struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(respBytes, &oa); err != nil || len(oa.Choices) == 0 {
				return nil, &FormatError{Message: "respuesta OpenAI inválida"}
			}
			return extractJSONArray(oa.Choices[0].Message.Content)
		}

		var gm struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(respBytes, &gm); err != nil || len(gm.Candidates) == 0 {
			return nil, &FormatError{Message: "Gemini no devolvió candidatos"}
		}
		var out strings.Builder
		for _, p := range gm.Candidates[0].Content.Parts {
			out.WriteString(p.Text)
		}
		return extractJSONArray(out.String())
	}
}

func callLibreTranslate(ctx context.Context, cli *http.Client, cfg Config, items []batchItem, stats *Result) ([]batchItem, error) {
	url := strings.TrimRight(cfg.LibreTranslateURL, "/") + "/translate"
	target := strings.Split(cfg.TargetLang, "-")[0]
	texts := make([]string, len(items))
	for i, it := range items {
		texts[i] = it.Text
	}
	payload := map[string]any{"q": texts, "source": "auto", "target": target, "format": "text"}
	if cfg.LibreTranslateAPIKey != "" {
		payload["api_key"] = cfg.LibreTranslateAPIKey
	}
	pb, _ := json.Marshal(payload)
	stats.APICalls++
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(pb))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		return nil, &TemporaryError{Message: "LibreTranslate: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		return nil, &QuotaError{Message: "Límite de LibreTranslate alcanzado", IsDaily: false, RetryAfter: 30 * time.Second}
	}
	if resp.StatusCode >= 500 {
		return nil, &TemporaryError{Message: fmt.Sprintf("LibreTranslate HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("LibreTranslate HTTP %d", resp.StatusCode)
	}
	var out struct {
		TranslatedText []string `json:"translatedText"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.TranslatedText) != len(items) {
		return nil, &FormatError{Message: "respuesta LibreTranslate inválida"}
	}
	res := make([]batchItem, len(items))
	for i, it := range items {
		res[i] = batchItem{ID: it.ID, Text: out.TranslatedText[i]}
	}
	return res, nil
}

func TranslateFile(ctx context.Context, srcPath, dstPath, sourceLang string, cfg Config, dataDir string, jobID int64, onProgress func(done, total int, lastSrc, lastTr string, batch []LinePreview)) (*Result, error) {
	if !cfg.HasKey() {
		return nil, errors.New("falta configurar el proveedor de traducción en Configuración")
	}
	parsed, err := ass.ParseFile(srcPath)
	if err != nil {
		return nil, err
	}
	entries := parsed.Entries
	total := len(entries)
	if total == 0 {
		return nil, errors.New("el subtítulo no contiene líneas traducibles")
	}
	isASS := parsed.Format == "ass"
	tr := LoadCheckpoint(dataDir, jobID, parsed.RawSHA)
	for _, e := range entries {
		if _, ok := tr[e.ID]; !ok && strings.TrimSpace(e.Text) == "" {
			tr[e.ID] = e.Text
		}
	}
	sysPrompt := strings.ReplaceAll(strings.ReplaceAll(cfg.Prompt, "{sourceLanguage}", sourceLang), "{targetLanguage}", cfg.TargetLang)
	timeout := time.Duration(cfg.RequestTimeout) * time.Second
	if timeout < 15*time.Second {
		timeout = 300 * time.Second
	}
	cli := &http.Client{Timeout: timeout}
	stats := &Result{TotalLines: total, Model: cfg.ActiveModel()}
	if onProgress != nil {
		onProgress(len(tr), total, "", "", nil)
	}

	var runChunk func(chunk []ass.Entry) error
	runChunk = func(chunk []ass.Entry) error {
		firstID, lastID := chunk[0].ID, chunk[len(chunk)-1].ID
		var before, after []string
		for j := maxInt(0, firstID-cfg.ContextBefore); j < firstID; j++ {
			t := entries[j].Text
			if cfg.ContextUseTranslated {
				if v, ok := tr[j]; ok {
					t = v
				}
			}
			clean := strings.TrimSpace(strings.ReplaceAll(ass.AssTagRe.ReplaceAllString(t, ""), `\N`, " "))
			if clean != "" {
				before = append(before, trunc(clean, 180))
			}
		}
		for j := lastID + 1; j < minInt(total, lastID+1+cfg.ContextAfter); j++ {
			clean := strings.TrimSpace(strings.ReplaceAll(ass.AssTagRe.ReplaceAllString(entries[j].Text, ""), `\N`, " "))
			if clean != "" {
				after = append(after, trunc(clean, 180))
			}
		}
		items := make([]batchItem, len(chunk))
		masks := make(map[int]map[string]string, len(chunk))
		orig := make(map[int]string, len(chunk))
		for i, e := range chunk {
			m, mp := ass.MaskText(e.Text, isASS, cfg.PreserveLineBreaks)
			items[i] = batchItem{ID: e.ID, Text: m}
			masks[e.ID] = mp
			orig[e.ID] = e.Text
		}
		rawOut, err := callJSONBatch(ctx, cli, cfg, sysPrompt, buildUserMessage(before, items, after), items, stats)
		if err != nil {
			var fe *FormatError
			if errors.As(err, &fe) && len(chunk) > 1 {
				mid := len(chunk) / 2
				stats.Retries++
				if e1 := runChunk(chunk[:mid]); e1 != nil {
					return e1
				}
				return runChunk(chunk[mid:])
			}
			return err
		}
		byID := map[int]string{}
		for _, obj := range rawOut {
			if _, ok := orig[obj.ID]; ok {
				byID[obj.ID] = obj.Text
			}
		}
		resolved := make(map[int]string, len(chunk))
		strict := len(chunk) > 1
		for _, e := range chunk {
			val, ok := byID[e.ID]
			if !ok {
				if len(chunk) > 1 {
					mid := len(chunk) / 2
					stats.Retries++
					if e1 := runChunk(chunk[:mid]); e1 != nil {
						return e1
					}
					return runChunk(chunk[mid:])
				}
				return &FormatError{Message: fmt.Sprintf("línea %d omitida en la respuesta", e.ID)}
			}
			un, err := ass.UnmaskText(orig[e.ID], val, masks[e.ID], isASS, cfg.PreserveLineBreaks, strict)
			if err != nil {
				if len(chunk) > 1 {
					mid := len(chunk) / 2
					stats.Retries++
					if e1 := runChunk(chunk[:mid]); e1 != nil {
						return e1
					}
					return runChunk(chunk[mid:])
				}
				return &FormatError{Message: err.Error()}
			}
			resolved[e.ID] = un
		}
		for k, v := range resolved {
			tr[k] = v
		}
		stats.Batches++
		SaveCheckpoint(dataDir, jobID, parsed.RawSHA, tr)
		if onProgress != nil {
			var ls, lt string
			previews := make([]LinePreview, 0, len(chunk))
			for _, ce := range chunk {
				previews = append(previews, LinePreview{ID: ce.ID, Source: ce.Text, Target: resolved[ce.ID]})
			}
			if len(chunk) > 0 {
				lastEntry := chunk[len(chunk)-1]
				ls = lastEntry.Text
				lt = resolved[lastEntry.ID]
			}
			onProgress(len(tr), total, ls, lt, previews)
		}
		return nil
	}

	var pending []ass.Entry
	for _, e := range entries {
		if _, ok := tr[e.ID]; !ok {
			pending = append(pending, e)
		}
	}
	bs := cfg.MaxBatchSize
	if bs < 1 {
		bs = 20
	}
	for i := 0; i < len(pending); i += bs {
		end := minInt(len(pending), i+bs)
		if err := runChunk(pending[i:end]); err != nil {
			return nil, err
		}
	}

	final := ass.Render(parsed, tr)
	if err := ass.AtomicWrite(dstPath, []byte(final)); err != nil {
		return nil, err
	}
	ClearCheckpoint(dataDir, jobID)
	for _, e := range entries {
		stats.CharsTranslated += len(e.Text)
	}
	return stats, nil
}

func TestProvider(provider, baseURL, apiKey, model string) (map[string]any, error) {
	cli := &http.Client{Timeout: 15 * time.Second}
	switch strings.ToLower(provider) {
	case "openai":
		if baseURL == "" || apiKey == "" {
			return nil, errors.New("falta URL o API key de OpenAI-compatible")
		}
		req, _ := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return map[string]any{"ok": true, "model": model}, nil
	case "libretranslate":
		if baseURL == "" {
			return nil, errors.New("falta URL de LibreTranslate")
		}
		req, _ := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/languages", nil)
		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return map[string]any{"ok": true, "model": "libretranslate"}, nil
	default:
		if apiKey == "" {
			return nil, errors.New("falta API key de Gemini")
		}
		if model == "" {
			model = "gemini-3.5-flash-lite"
		}
		body, _ := json.Marshal(map[string]any{
			"contents":         []map[string]any{{"role": "user", "parts": []map[string]string{{"text": "Reply OK"}}}},
			"generationConfig": map[string]any{"temperature": 0.0, "maxOutputTokens": 5},
		})
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/%s:generateContent", geminiBase, model), bytes.NewReader(body))
		req.Header.Set("x-goog-api-key", apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return map[string]any{"ok": true, "model": model}, nil
	}
}

func ListGeminiModels(apiKey string) ([]string, error) {
	if apiKey == "" {
		return nil, errors.New("falta API key de Gemini")
	}
	cli := &http.Client{Timeout: 15 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, geminiBase+"?pageSize=100", nil)
	req.Header.Set("x-goog-api-key", apiKey)
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Models []struct {
			Name                       string   `json:"name"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	var out []string
	for _, m := range parsed.Models {
		ok := false
		for _, method := range m.SupportedGenerationMethods {
			if method == "generateContent" {
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		name := strings.TrimPrefix(m.Name, "models/")
		if strings.HasPrefix(name, "gemini-") {
			out = append(out, name)
		}
	}
	return out, nil
}

func powInt(base, exp int) int {
	r := 1
	for i := 0; i < exp; i++ {
		r *= base
	}
	return r
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
