package ass

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestASSMaskAndRoundtrip(t *testing.T) {
	src := `{\i1}Hello world!{\i0}\NHow are you?`
	masked, mp := MaskText(src, true, true)
	if !strings.Contains(masked, "⟦T0⟧") || !strings.Contains(masked, "⟦NL⟧") {
		t.Fatalf("unexpected masked text: %s", masked)
	}
	out, err := UnmaskText(src, "⟦T0⟧¡Hola mundo!⟦T1⟧⟦NL⟧¿Cómo estás?", mp, true, true, true)
	if err != nil {
		t.Fatalf("unmask failed: %v", err)
	}
	want := `{\i1}¡Hola mundo!{\i0}\N¿Cómo estás?`
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestASSMissingTagStrictAndFallback(t *testing.T) {
	src := `{\i1}Hello{\i0}`
	_, mp := MaskText(src, true, true)
	if _, err := UnmaskText(src, "¡Hola!", mp, true, true, true); err == nil {
		t.Fatal("expected error in strict mode when tag is missing")
	}
	got, err := UnmaskText(src, "¡Hola!", mp, true, true, false)
	if err != nil || got != `{\i1}¡Hola!` {
		t.Fatalf("unexpected fallback result: %q err=%v", got, err)
	}
}

func TestSRTMultilineCollapse(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ep.en.srt")
	raw := "1\n00:00:01,000 --> 00:00:03,000\nHello\nWorld\n"
	if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseFile(p)
	if err != nil || len(parsed.Entries) != 1 {
		t.Fatalf("parse failed: %v len=%d", err, len(parsed.Entries))
	}
	_, mp := MaskText(parsed.Entries[0].Text, false, true)
	out, err := UnmaskText(parsed.Entries[0].Text, "Hola mundo", mp, false, true, true)
	if err != nil || out != "Hola mundo" {
		t.Fatalf("got %q err=%v", out, err)
	}
}

func TestStrayArtifactCleanup(t *testing.T) {
	got := StrayArtifactRe.ReplaceAllString(`¿En serio?!x\NBueno.`, "$1$2")
	want := `¿En serio?!\NBueno.`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	got2 := StrayArtifactRe.ReplaceAllString(`¿Qué?a`, "$1$2")
	want2 := `¿Qué?`
	if got2 != want2 {
		t.Fatalf("got %q want %q", got2, want2)
	}
}
