import json
import tempfile
import unittest
from pathlib import Path

import httpx

from app.gemini_translator import (
    GeminiBatchFormatError,
    _extract_json_array,
    clear_checkpoint,
    load_checkpoint,
    mask_text,
    parse_quota_error,
    parse_subtitle_file,
    render_subtitle,
    save_checkpoint,
    unmask_text,
)
from app.main import build_target_path


SAMPLE_ASS = """[Script Info]
Title: Sample
ScriptType: v4.00+

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\\i1}Hello world!{\\i0}\\NHow are you?
Dialogue: 0,0:00:04.00,0:00:06.00,Default,,0,0,0,,I am fine, thanks.
"""

SAMPLE_SRT = """1
00:00:01,000 --> 00:00:03,000
Hello world!
How are you?

2
00:00:04,000 --> 00:00:06,000
I am fine, thanks.
"""


class TestSubtitleParsingAndMasking(unittest.TestCase):
    def test_ass_roundtrip_preserves_headers_and_tags(self):
        with tempfile.TemporaryDirectory() as td:
            p = Path(td) / "ep.en.ass"
            p.write_text(SAMPLE_ASS, encoding="utf-8")
            parsed = parse_subtitle_file(p)
            self.assertEqual(parsed["format"], "ass")
            self.assertEqual(len(parsed["entries"]), 2)

            src = parsed["entries"][0]["text"]
            masked, mapping = mask_text(src, is_ass=True, preserve_line_breaks=True)
            self.assertIn("⟦T0⟧", masked)
            self.assertIn("⟦T1⟧", masked)
            self.assertIn("⟦NL⟧", masked)

            tr_masked = "⟦T0⟧¡Hola mundo!⟦T1⟧⟦NL⟧¿Cómo estás?"
            restored = unmask_text(src, tr_masked, mapping, is_ass=True, preserve_line_breaks=True)
            self.assertEqual(restored, r"{\i1}¡Hola mundo!{\i0}\N¿Cómo estás?")

            out = render_subtitle(parsed, {0: restored, 1: "Estoy bien, gracias."})
            self.assertIn("[Script Info]", out)
            self.assertIn(r"Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\i1}¡Hola mundo!{\i0}\N¿Cómo estás?", out)
            self.assertIn("Dialogue: 0,0:00:04.00,0:00:06.00,Default,,0,0,0,,Estoy bien, gracias.", out)

    def test_ass_missing_tag_raises_when_strict(self):
        src = r"{\i1}Hello{\i0}"
        masked, mapping = mask_text(src, is_ass=True, preserve_line_breaks=True)
        self.assertIn("⟦T0⟧", masked)
        with self.assertRaises(GeminiBatchFormatError):
            unmask_text(src, "¡Hola!", mapping, is_ass=True, preserve_line_breaks=True, strict_tags=True)

    def test_ass_missing_tag_fallback_when_non_strict(self):
        src = r"{\i1}Hello{\i0}"
        _, mapping = mask_text(src, is_ass=True, preserve_line_breaks=True)
        out = unmask_text(src, "¡Hola!", mapping, is_ass=True, preserve_line_breaks=True, strict_tags=False)
        self.assertEqual(out, r"{\i1}¡Hola!")

    def test_srt_roundtrip_and_multiline_collapse(self):
        with tempfile.TemporaryDirectory() as td:
            p = Path(td) / "ep.en.srt"
            p.write_text(SAMPLE_SRT, encoding="utf-8")
            parsed = parse_subtitle_file(p)
            self.assertEqual(parsed["format"], "srt")
            self.assertEqual(len(parsed["entries"]), 2)

            src = parsed["entries"][0]["text"]
            masked, mapping = mask_text(src, is_ass=False, preserve_line_breaks=True)
            self.assertIn("⟦NL⟧", masked)
            # Simulate model dropping line break token -> collapses cleanly to single line
            collapsed = unmask_text(src, "¡Hola mundo! ¿Cómo estás?", mapping, is_ass=False, preserve_line_breaks=True)
            self.assertEqual(collapsed, "¡Hola mundo! ¿Cómo estás?")

            out = render_subtitle(parsed, {0: collapsed, 1: "Estoy bien, gracias."})
            self.assertIn("00:00:01,000 --> 00:00:03,000", out)
            self.assertIn("¡Hola mundo! ¿Cómo estás?", out)

    def test_checkpoint_save_load_clear(self):
        with tempfile.TemporaryDirectory() as td:
            d = Path(td)
            save_checkpoint(d, 42, "abc123", {0: "Hola", 1: "Mundo"})
            loaded = load_checkpoint(d, 42, "abc123")
            self.assertEqual(loaded, {0: "Hola", 1: "Mundo"})
            # Mismatched source hash invalidates checkpoint safely
            self.assertEqual(load_checkpoint(d, 42, "other"), {})
            clear_checkpoint(d, 42)
            self.assertEqual(load_checkpoint(d, 42, "abc123"), {})

    def test_quota_error_parsing(self):
        daily_body = json.dumps({
            "error": {"code": 429, "status": "RESOURCE_EXHAUSTED", "message": "Quota exceeded PerDay", "details": []}
        })
        err = parse_quota_error(429, daily_body, httpx.Headers({}))
        self.assertIsNotNone(err)
        self.assertTrue(err.is_daily)

        min_body = '{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"PerMinute","retryDelay":"12.5s"}}'
        err2 = parse_quota_error(429, min_body, httpx.Headers({}))
        self.assertIsNotNone(err2)
        self.assertFalse(err2.is_daily)
        self.assertAlmostEqual(err2.retry_after, 12.5)

    def test_extract_json_array_with_fences(self):
        arr = _extract_json_array('```json\n[{"id": 0, "text": "Hola"}]\n```')
        self.assertEqual(arr, [{"id": 0, "text": "Hola"}])

    def test_build_target_path(self):
        p = Path("/data/anime/Show/Season 1/Show - S01E01.en.ass")
        self.assertEqual(build_target_path(p, "en", "es-MX").name, "Show - S01E01.es-MX.ass")
        p2 = Path("/data/movies/Movie/Movie.eng.srt")
        self.assertEqual(build_target_path(p2, "en", "es-MX").name, "Movie.es-MX.srt")


if __name__ == "__main__":
    unittest.main()
