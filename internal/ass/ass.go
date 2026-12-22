package ass

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	AssTagRe         = regexp.MustCompile(`\{[^}]*\}`)
	PlaceholderRe    = regexp.MustCompile(`⟦(?:T\d+|NL|nl|SP)⟧`)
	TagTokenRe       = regexp.MustCompile(`⟦T\d+⟧`)
	LeadingAssTagsRe = regexp.MustCompile(`^((?:\{[^}]*\})+)`)
	OpEdKaraRe       = regexp.MustCompile(`(?i)(^|[^a-z])(op|ed|opening|ending|romaji|kanji|kara|karaoke|lyric|lyrics|credit|credits|staff|logo|eyecatch)([^a-z]|$)`)
	VectorDrawRe     = regexp.MustCompile(`(?i)\\p[1-9]\b`)
	FxTagRe          = regexp.MustCompile(`(?i)\\(pos|move|org|clip|iclip|frz|fscx|fscy|fad|k|kf|ko)\b`)
	StrayArtifactRe  = regexp.MustCompile(`([?!])[a-z](\s*(?:\\N|$))`)
)

type Entry struct {
	ID   int
	Text string
}

type TemplateItem struct {
	IsEvent bool
	ID      int
	Prefix  string
	Ending  string
	Raw     string
	Header  []string
}

type ParsedSubtitle struct {
	Format   string // "ass" | "srt"
	Ext      string
	Newline  string
	Entries  []Entry
	Template []TemplateItem
	RawSHA   string
}

func SHA256Text(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func AtomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".subm-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o644)
	return os.Rename(tmpName, path)
}

func ReadText(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(string(b), "\ufeff"), nil
}

func SplitLinesKeepEnds(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func SplitAssDialogue(line string) ([]string, bool) {
	trimmed := strings.TrimRight(line, "\r\n")
	parts := strings.SplitN(trimmed, ",", 10)
	if len(parts) != 10 {
		return nil, false
	}
	return parts, true
}

func ParseFile(path string) (*ParsedSubtitle, error) {
	raw, err := ReadText(path)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".ass", ".ssa":
		return ParseASS(raw, ext)
	case ".srt", ".vtt":
		return ParseSRT(raw, ext), nil
	default:
		return nil, fmt.Errorf("formato no soportado: %s", ext)
	}
}

func ParseASS(raw, ext string) (*ParsedSubtitle, error) {
	p := &ParsedSubtitle{Format: "ass", Ext: ext, RawSHA: SHA256Text(raw)}
	for _, line := range SplitLinesKeepEnds(raw) {
		if strings.HasPrefix(line, "Dialogue:") {
			parts, ok := SplitAssDialogue(line)
			if !ok {
				return nil, errors.New("evento Dialogue inválido en ASS")
			}
			stripped := strings.TrimRight(line, "\r\n")
			ending := line[len(stripped):]
			prefix := strings.Join(parts[:9], ",") + ","
			id := len(p.Entries)
			p.Entries = append(p.Entries, Entry{ID: id, Text: parts[9]})
			p.Template = append(p.Template, TemplateItem{IsEvent: true, ID: id, Prefix: prefix, Ending: ending})
		} else {
			p.Template = append(p.Template, TemplateItem{Raw: line})
		}
	}
	return p, nil
}

func ParseSRT(raw, ext string) *ParsedSubtitle {
	nl := "\n"
	if strings.Contains(raw, "\r\n") {
		nl = "\r\n"
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.Trim(norm, "\n")
	blocks := regexp.MustCompile(`\n{2,}`).Split(norm, -1)
	p := &ParsedSubtitle{Format: "srt", Ext: ext, Newline: nl, RawSHA: SHA256Text(raw)}
	for _, blk := range blocks {
		lines := strings.Split(blk, "\n")
		tsIdx := -1
		for i, ln := range lines {
			if strings.Contains(ln, "-->") {
				tsIdx = i
				break
			}
		}
		if tsIdx == -1 {
			p.Template = append(p.Template, TemplateItem{Raw: blk})
			continue
		}
		id := len(p.Entries)
		body := strings.Join(lines[tsIdx+1:], "\n")
		p.Entries = append(p.Entries, Entry{ID: id, Text: body})
		p.Template = append(p.Template, TemplateItem{IsEvent: true, ID: id, Header: lines[:tsIdx+1]})
	}
	return p
}

func Render(p *ParsedSubtitle, tr map[int]string) string {
	var b strings.Builder
	if p.Format == "ass" {
		for _, it := range p.Template {
			if !it.IsEvent {
				b.WriteString(it.Raw)
				continue
			}
			txt := strings.ReplaceAll(strings.ReplaceAll(tr[it.ID], "\r", ""), "\n", `\N`)
			b.WriteString(it.Prefix)
			b.WriteString(txt)
			b.WriteString(it.Ending)
		}
		return b.String()
	}
	nl := p.Newline
	if nl == "" {
		nl = "\n"
	}
	for i, it := range p.Template {
		if i > 0 {
			b.WriteString(nl + nl)
		}
		if !it.IsEvent {
			b.WriteString(it.Raw)
			continue
		}
		body := strings.ReplaceAll(strings.ReplaceAll(tr[it.ID], "\r\n", "\n"), "\r", "\n")
		lines := append(append([]string{}, it.Header...), strings.Split(body, "\n")...)
		b.WriteString(strings.Join(lines, nl))
	}
	b.WriteString(nl)
	return b.String()
}

func MaskText(text string, isASS, preserveBreaks bool) (string, map[string]string) {
	mapping := map[string]string{}
	out := text
	if isASS {
		idx := 0
		out = AssTagRe.ReplaceAllStringFunc(out, func(m string) string {
			tok := fmt.Sprintf("⟦T%d⟧", idx)
			mapping[tok] = m
			idx++
			return tok
		})
		if preserveBreaks {
			out = strings.ReplaceAll(out, `\N`, "⟦NL⟧")
			out = strings.ReplaceAll(out, `\n`, "⟦nl⟧")
			out = strings.ReplaceAll(out, `\h`, "⟦SP⟧")
		} else {
			out = strings.ReplaceAll(out, `\N`, " ")
			out = strings.ReplaceAll(out, `\n`, " ")
			out = strings.ReplaceAll(out, `\h`, " ")
		}
	} else {
		if preserveBreaks {
			out = strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", "\n"), "\n", "⟦NL⟧")
		} else {
			out = strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", " "), "\n", " ")
		}
	}
	return out, mapping
}

func UnmaskText(orig, translated string, mapping map[string]string, isASS, preserveBreaks, strictTags bool) (string, error) {
	out := strings.TrimSpace(translated)
	if strings.TrimSpace(orig) != "" && out == "" {
		return "", errors.New("traducción vacía devuelta por el proveedor")
	}
	if isASS {
		var missing []string
		for tok := range mapping {
			if !strings.Contains(out, tok) {
				missing = append(missing, tok)
			}
		}
		if len(missing) > 0 {
			if strictTags {
				return "", fmt.Errorf("tags ASS omitidos: %s", strings.Join(missing, ", "))
			}
			prefix := LeadingAssTagsRe.FindString(orig)
			cleaned := strings.TrimSpace(PlaceholderRe.ReplaceAllString(out, ""))
			if cleaned == "" {
				return "", errors.New("traducción vacía tras limpiar tokens ASS")
			}
			return prefix + cleaned, nil
		}
		for tok, rawTag := range mapping {
			out = strings.ReplaceAll(out, tok, rawTag)
		}
		out = PlaceholderRe.ReplaceAllStringFunc(out, func(m string) string {
			switch m {
			case "⟦NL⟧":
				if preserveBreaks {
					return `\N`
				}
				return " "
			case "⟦nl⟧":
				if preserveBreaks {
					return `\n`
				}
				return " "
			case "⟦SP⟧":
				if preserveBreaks {
					return `\h`
				}
				return " "
			default:
				return ""
			}
		})
		return out, nil
	}

	srcNL := strings.Count(strings.ReplaceAll(orig, "\r\n", "\n"), "\n")
	outNL := strings.Count(out, "⟦NL⟧")
	if preserveBreaks && srcNL > 0 && outNL != srcNL {
		out = strings.ReplaceAll(out, "⟦NL⟧", " ")
		out = strings.ReplaceAll(out, "⟦nl⟧", " ")
		out = strings.ReplaceAll(out, "⟦SP⟧", " ")
		out = regexp.MustCompile(`\s{2,}`).ReplaceAllString(strings.TrimSpace(out), " ")
	} else {
		out = strings.ReplaceAll(out, "⟦NL⟧", "\n")
		out = strings.ReplaceAll(out, "⟦nl⟧", "\n")
		out = strings.ReplaceAll(out, "⟦SP⟧", " ")
	}
	out = TagTokenRe.ReplaceAllString(out, "")
	return strings.TrimSpace(out), nil
}

func CountLines(path string) int {
	txt, err := ReadText(path)
	if err != nil {
		return 0
	}
	ext := strings.ToLower(filepath.Ext(path))
	n := 0
	for _, ln := range strings.Split(txt, "\n") {
		if ext == ".ass" || ext == ".ssa" {
			if strings.HasPrefix(ln, "Dialogue:") {
				n++
			}
		} else if strings.Contains(ln, "-->") {
			n++
		}
	}
	return n
}

func CleanArtifacts(path string) int {
	raw, err := ReadText(path)
	if err != nil {
		return 0
	}
	ext := strings.ToLower(filepath.Ext(path))
	fixed := 0
	lines := SplitLinesKeepEnds(raw)
	for i, ln := range lines {
		if ext == ".ass" || ext == ".ssa" {
			if strings.HasPrefix(ln, "Dialogue:") {
				if parts, ok := SplitAssDialogue(ln); ok {
					cleaned := StrayArtifactRe.ReplaceAllString(parts[9], "$1$2")
					if cleaned != parts[9] {
						fixed++
						parts[9] = cleaned
						end := ln[len(strings.TrimRight(ln, "\r\n")):]
						lines[i] = strings.Join(parts, ",") + end
					}
				}
			}
		} else if !strings.Contains(ln, "-->") {
			cleaned := StrayArtifactRe.ReplaceAllString(ln, "$1$2")
			if cleaned != ln {
				fixed++
				lines[i] = cleaned
			}
		}
	}
	if fixed > 0 {
		_ = AtomicWrite(path, []byte(strings.Join(lines, "")))
	}
	return fixed
}

// --- ASS sign compaction & restoration plan ---

type PlanEntry struct {
	Raw    string
	IsRef  bool
	Index  int
	Prefix string
	Tags   string
	End    string
	IsSign bool
}

type Plan struct {
	Layout      []PlanEntry `json:"layout"`
	Positions   int         `json:"positions"`
	Signs       int         `json:"signs"`
	SourceSHA   string      `json:"source_sha"`
	TargetSHA   string      `json:"target_sha,omitempty"`
	FinalEvents int         `json:"final_events,omitempty"`
}

func PrepareASS(original string, compact bool) (string, *Plan, error) {
	lines := SplitLinesKeepEnds(original)
	partsBy := make([][]string, len(lines))
	cleanBy := make([]string, len(lines))
	eligible := make([]bool, len(lines))
	fxCounts := map[string]int{}
	origCount := 0

	for i, line := range lines {
		if !strings.HasPrefix(line, "Dialogue:") {
			continue
		}
		origCount++
		parts, ok := SplitAssDialogue(line)
		if !ok {
			return "", nil, errors.New("evento Dialogue inválido en la pista ASS")
		}
		partsBy[i] = parts
		clean := strings.TrimSpace(AssTagRe.ReplaceAllString(parts[9], ""))
		cleanBy[i] = clean
		eligible[i] = !compact || (clean != "" && !OpEdKaraRe.MatchString(parts[3]) && !VectorDrawRe.MatchString(parts[9]))
		if compact && eligible[i] && FxTagRe.MatchString(parts[9]) {
			key := strings.ToLower(clean)
			fxCounts[key]++
		}
	}

	var out strings.Builder
	plan := &Plan{}
	signIdx := map[string]int{}
	trCount := 0

	for i, line := range lines {
		parts := partsBy[i]
		if len(parts) == 0 {
			out.WriteString(line)
			plan.Layout = append(plan.Layout, PlanEntry{Raw: line})
			continue
		}
		if !eligible[i] {
			plan.Layout = append(plan.Layout, PlanEntry{Raw: line})
			continue
		}
		stripped := strings.TrimRight(line, "\r\n")
		end := line[len(stripped):]
		prefix := strings.Join(parts[:9], ",") + ","
		clean := cleanBy[i]
		key := strings.ToLower(clean)
		isSign := compact && FxTagRe.MatchString(parts[9]) && fxCounts[key] >= 2
		if isSign {
			tags := LeadingAssTagsRe.FindString(parts[9])
			if _, ok := signIdx[key]; !ok {
				idx := len(signIdx)
				signIdx[key] = trCount
				rep := append([]string{}, parts[:9]...)
				rep[4] = fmt.Sprintf("SUBM_SIGN_%d", idx)
				e := end
				if e == "" {
					e = "\n"
				}
				out.WriteString(strings.Join(rep, ",") + "," + clean + e)
				trCount++
			}
			plan.Layout = append(plan.Layout, PlanEntry{IsRef: true, Index: signIdx[key], Prefix: prefix, Tags: tags, End: end, IsSign: true})
		} else {
			plan.Layout = append(plan.Layout, PlanEntry{IsRef: true, Index: trCount, Prefix: prefix, End: end})
			out.WriteString(line)
			trCount++
		}
	}

	minimum := 40
	if origCount < 120 {
		minimum = origCount / 4
		if minimum < 10 {
			minimum = 10
		}
	}
	if compact && trCount < minimum {
		if origCount >= 120 && trCount < 5 {
			return "", nil, errors.New("la pista ASS contiene menos de cinco bloques traducibles")
		}
		if origCount < 120 {
			return PrepareASS(original, false)
		}
	}
	plan.Positions = trCount
	plan.Signs = len(signIdx)
	res := out.String()
	plan.SourceSHA = SHA256Text(res)
	return res, plan, nil
}

func SavePlan(path string, p *Plan) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return AtomicWrite(path, b)
}

func LoadPlan(path string) (*Plan, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Plan
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func FinalizeASS(srcPath, targetPath, planPath string) (int, int, error) {
	plan, err := LoadPlan(planPath)
	if err != nil {
		return 0, 0, err
	}
	trText, err := ReadText(targetPath)
	if err != nil {
		return 0, 0, err
	}
	if plan.TargetSHA != "" && SHA256Text(trText) == plan.TargetSHA {
		return plan.FinalEvents, plan.Signs, nil
	}
	srcText, err := ReadText(srcPath)
	if err != nil {
		return 0, 0, err
	}
	if SHA256Text(srcText) != plan.SourceSHA {
		return 0, 0, errors.New("el ASS de origen cambió durante la traducción")
	}
	srcParsed, err := ParseASS(srcText, ".ass")
	if err != nil {
		return 0, 0, err
	}
	trParsed, err := ParseASS(trText, ".ass")
	if err != nil {
		return 0, 0, err
	}
	if len(srcParsed.Entries) != plan.Positions || len(trParsed.Entries) != plan.Positions {
		return 0, 0, fmt.Errorf("ASS incompleto: %d/%d posiciones", len(trParsed.Entries), plan.Positions)
	}
	vals := make([]string, plan.Positions)
	for i := 0; i < plan.Positions; i++ {
		if strings.TrimSpace(srcParsed.Entries[i].Text) != "" && strings.TrimSpace(trParsed.Entries[i].Text) == "" {
			return 0, 0, fmt.Errorf("traducción vacía en posición %d", i)
		}
		vals[i] = trParsed.Entries[i].Text
	}
	var b strings.Builder
	for _, entry := range plan.Layout {
		if !entry.IsRef {
			b.WriteString(entry.Raw)
			continue
		}
		val := vals[entry.Index]
		if entry.IsSign {
			val = strings.TrimSpace(AssTagRe.ReplaceAllString(val, ""))
			if val == "" {
				return 0, 0, errors.New("hay un cartel animado sin traducción")
			}
		}
		b.WriteString(entry.Prefix)
		b.WriteString(entry.Tags)
		b.WriteString(val)
		b.WriteString(entry.End)
	}
	final := b.String()
	finalParsed, _ := ParseASS(final, ".ass")
	plan.FinalEvents = len(finalParsed.Entries)
	plan.TargetSHA = SHA256Text(final)
	_ = SavePlan(planPath, plan)
	if err := AtomicWrite(targetPath, []byte(final)); err != nil {
		return 0, 0, err
	}
	return plan.FinalEvents, plan.Signs, nil
}
