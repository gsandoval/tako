package tako_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gsandoval/tako"
)

type testQAAnalysis struct {
	Transcript string   `json:"transcript"`
	Headline   string   `json:"headline"`
	Theme      string   `json:"theme"`
	Segments   []string `json:"segments"`
}

var (
	testAIHandle = tako.AI("test-ai", tako.AIConfig{Profile: tako.AIFast, System: "Analyze voice questions."})
	testQAGen    = tako.AIGenerate[testQAAnalysis](testAIHandle, "Extract transcript, headline, theme, and 4 segments.")
)

func TestAIAndAIGenerate(t *testing.T) {
	app := tako.NewTestApp(t)
	ctx := app.Ctx()

	audioText := "How does Google Drive storage TTL reaper work when a channel expires?"
	txt, err := testAIHandle.Transcribe(ctx, tako.Blob{
		Reader:      bytes.NewReader([]byte(audioText)),
		ContentType: "audio/webm;codecs=opus",
		Size:        int64(len(audioText)),
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if !strings.Contains(txt, "Google Drive storage TTL") {
		t.Fatalf("Transcribe got %q, want substring 'Google Drive storage TTL'", txt)
	}

	vec, err := testAIHandle.Embed(ctx, audioText)
	if err != nil || len(vec) == 0 {
		t.Fatalf("Embed: err=%v, len=%d", err, len(vec))
	}

	out, err := testQAGen.Generate(ctx, "Existing themes: Storage & TTL, Scaling & Jobs", tako.Blob{
		Reader:      bytes.NewReader([]byte(audioText)),
		ContentType: "audio/webm",
		Size:        int64(len(audioText)),
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.Contains(out.Transcript, "Google Drive storage TTL") {
		t.Fatalf("unexpected transcript: %q", out.Transcript)
	}
	if out.Theme != "Storage & TTL" {
		t.Fatalf("theme = %q, want Storage & TTL", out.Theme)
	}
	if out.Headline == "" {
		t.Fatalf("expected non-empty headline")
	}
	if len(out.Segments) != 4 {
		t.Fatalf("segments len = %d, want 4 (%v)", len(out.Segments), out.Segments)
	}
}
