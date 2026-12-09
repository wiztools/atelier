package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zalando/go-keyring"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func waitForStreamCleanup(t *testing.T, app *App, requestID string) {
	t.Helper()
	for range 100 {
		app.streamsMu.Lock()
		_, exists := app.streams[requestID]
		app.streamsMu.Unlock()
		if !exists {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("stream %q did not clean up", requestID)
}

func harnessStepByKind(t *testing.T, steps []any, kind string) map[string]any {
	t.Helper()
	for _, step := range steps {
		typed, ok := step.(map[string]any)
		if ok && typed["kind"] == kind {
			return typed
		}
	}
	t.Fatalf("harness steps missing %q: %+v", kind, steps)
	return nil
}

func historyImagesForTest(contents []HistoryContent) []HistoryContent {
	images := []HistoryContent{}
	for _, content := range contents {
		if content.Type == "image" {
			images = append(images, content)
		}
	}
	return images
}

func historyTextForTest(contents []HistoryContent, contentType string) string {
	for _, content := range contents {
		if content.Type == contentType {
			return content.Text
		}
	}
	return ""
}

func TestNormalizeBaseURL(t *testing.T) {
	got, err := normalizeBaseURL("localhost:11434/")
	if err != nil {
		t.Fatalf("normalizeBaseURL returned error: %v", err)
	}
	if got != "http://localhost:11434" {
		t.Fatalf("normalizeBaseURL = %q, want %q", got, "http://localhost:11434")
	}
}

func TestNormalizeImagePayload(t *testing.T) {
	payload := normalizeImagePayload("iVBORw0KGgo=")
	if payload != "data:image/png;base64,iVBORw0KGgo=" {
		t.Fatalf("normalizeImagePayload = %q", payload)
	}

	dataURL := "data:image/png;base64,iVBORw0KGgo="
	if normalizeImagePayload(dataURL) != dataURL {
		t.Fatal("data URL should pass through unchanged")
	}
}

func TestCollectImagesFromSingularImageField(t *testing.T) {
	raw := []byte(`{"model":"x/z-image-turbo:latest","response":"","done_reason":"stop","image":"iVBORw0KGgo="}`)
	images := collectImagesFromJSON(raw)
	if len(images) != 1 {
		t.Fatalf("collectImagesFromJSON returned %d images, want 1", len(images))
	}
	if images[0] != "data:image/png;base64,iVBORw0KGgo=" {
		t.Fatalf("image = %q", images[0])
	}
}

func TestCompactRawResponseRedactsImageData(t *testing.T) {
	raw := []byte(`{"image":"iVBORw0KGgo="}`)
	compact := compactRawResponse(raw)
	if compact == `{"image":"iVBORw0KGgo="}` {
		t.Fatal("compact raw response should redact image data")
	}
}

func TestDecodeImagePayload(t *testing.T) {
	data, extension, err := decodeImagePayload("data:image/png;base64,iVBORw0KGgo=")
	if err != nil {
		t.Fatalf("decodeImagePayload returned error: %v", err)
	}
	if len(data) != 8 {
		t.Fatalf("decoded data length = %d, want 8", len(data))
	}
	if extension != ".png" {
		t.Fatalf("extension = %q, want .png", extension)
	}
}

// TestDecodeImagePayloadArtifactURL guards the Download-image path for
// conversations loaded from history: hydrateHistoryContent rewrites images to
// "/atelier-artifact/<abs-path>" URLs, and SaveImage must resolve those to the
// file on disk instead of trying to base64-decode the URL string (which failed
// with "illegal base64 data at input byte 8").
func TestDecodeImagePayloadArtifactURL(t *testing.T) {
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01}
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "generated.png")
	if err := os.WriteFile(imgPath, pngBytes, 0644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	data, extension, err := decodeImagePayload(artifactPrefix + imgPath)
	if err != nil {
		t.Fatalf("decodeImagePayload(artifact URL) returned error: %v", err)
	}
	if !bytes.Equal(data, pngBytes) {
		t.Fatalf("decoded bytes = %v, want %v", data, pngBytes)
	}
	if extension != ".png" {
		t.Fatalf("extension = %q, want .png", extension)
	}
}

func TestNormalizeImagePayloadRejectsNonImageBase64(t *testing.T) {
	if normalizeImagePayload("stop") != "" {
		t.Fatal("non-image base64 should not be treated as a renderable image")
	}
}

// heifTestImage builds a minimal ISO BMFF payload: an ftyp box whose major
// brand is the given fourcc ("heic", "mif1", "avif", ...). Real HEIF files
// carry more boxes, but the sniff only reads the ftyp header.
func heifTestImage(brand string) []byte {
	data := make([]byte, 32)
	binary.BigEndian.PutUint32(data[0:4], uint32(len(data)))
	copy(data[4:8], "ftyp")
	copy(data[8:12], brand)
	copy(data[16:20], brand)
	return data
}

// TestDecodeImagePayloadHEIF pins iPhone HEIF attachment persistence: a HEIF
// payload — whether as a data URL (hydrate/history paths) or as the bare
// base64 the frontend sends for the current turn — must decode and persist
// with a .heic artifact, not fail the whole turn ("payload is not a supported
// image"), which used to lose the conversation before it reached the sidebar.
func TestDecodeImagePayloadHEIF(t *testing.T) {
	heif := heifTestImage("heic")
	encoded := base64.StdEncoding.EncodeToString(heif)

	t.Run("data URL keeps its declared type", func(t *testing.T) {
		data, extension, err := decodeImagePayload("data:image/heif;base64," + encoded)
		if err != nil {
			t.Fatalf("decodeImagePayload returned error: %v", err)
		}
		if !bytes.Equal(data, heif) {
			t.Fatalf("decoded bytes = %v, want the HEIF fixture", data)
		}
		if extension != ".heic" {
			t.Fatalf("extension = %q, want .heic", extension)
		}
	})
	t.Run("bare base64 sniffs the format", func(t *testing.T) {
		data, extension, err := decodeImagePayload(encoded)
		if err != nil {
			t.Fatalf("decodeImagePayload returned error: %v", err)
		}
		if !bytes.Equal(data, heif) {
			t.Fatalf("decoded bytes = %v, want the HEIF fixture", data)
		}
		if extension != ".heic" {
			t.Fatalf("extension = %q, want .heic", extension)
		}
	})
	t.Run("bare base64 JPEG is not mislabeled png", func(t *testing.T) {
		jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
		_, extension, err := decodeImagePayload(base64.StdEncoding.EncodeToString(jpeg))
		if err != nil {
			t.Fatalf("decodeImagePayload returned error: %v", err)
		}
		if extension != ".jpg" {
			t.Fatalf("extension = %q, want .jpg", extension)
		}
	})
}

// TestImageBytesSniffing pins the magic-byte table behind isImageBytes: the
// HEIF family (HEIC/HEIF brands), AVIF, JPEG 2000, TIFF, and BMP — every
// format macOS sips reads — are images, while an ISO BMFF container with a
// video brand (mp42) and random bytes are not.
func TestImageBytesSniffing(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"heic major brand", heifTestImage("heic"), true},
		{"mif1 HEIF brand", heifTestImage("mif1"), true},
		{"msf1 sequence brand", heifTestImage("msf1"), true},
		{"avif brand", heifTestImage("avif"), true},
		{"jp2 brand", heifTestImage("jp2 "), true},
		{"compatible-only brand", append(heifTestImage("mif1"), heifTestImage("heic")...), true},
		{"mp4 video brand", heifTestImage("mp42"), false},
		{"truncated ftyp", heifTestImage("heic")[:10], false},
		{"tiff little-endian", []byte{'I', 'I', 0x2a, 0x00, 0x00, 0x00, 0x00, 0x00}, true},
		{"tiff big-endian", []byte{'M', 'M', 0x00, 0x2a, 0x00, 0x00, 0x00, 0x00}, true},
		{"bmp", append([]byte("BM"), make([]byte, 16)...), true},
		{"random bytes", []byte("not an image at all"), false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		if got := isImageBytes(tc.data); got != tc.want {
			t.Errorf("%s: isImageBytes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestLatestUserImagesNormalizesBareBase64 pins the seam between the
// frontend's image payloads (bare base64, Ollama's wire shape) and the
// AttachedImages consumers (data URLs — decodeMediaDataURL requires the
// data: header): latestUserImages must wrap bare base64 with its sniffed
// media type so same-turn attachments reach the local CLI tools.
func TestLatestUserImagesNormalizesBareBase64(t *testing.T) {
	heif := heifTestImage("heic")
	bare := base64.StdEncoding.EncodeToString(heif)
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})

	messages := []ChatMessage{
		{Role: "assistant", Content: "hi"},
		{Role: "user", Content: "convert this", Images: []string{bare, dataURL, "garbage!!"}},
	}
	got := latestUserImages(messages)
	if len(got) != 2 {
		t.Fatalf("latestUserImages returned %d images (%v), want 2 (bare + data URL, garbage dropped)", len(got), got)
	}
	if !strings.HasPrefix(got[0], "data:image/heic;base64,") {
		t.Fatalf("bare HEIF base64 normalized to %q, want a data:image/heic URL", got[0][:40])
	}
	if got[1] != dataURL {
		t.Fatalf("data URL passthrough = %q, want unchanged", got[1])
	}
}

func TestSanitizeFilename(t *testing.T) {
	got := sanitizeFilename(`bad/name:image?.png`)
	if got != "bad-name-image-.png" {
		t.Fatalf("sanitizeFilename = %q", got)
	}
}

func TestCompactString(t *testing.T) {
	if got := compactString("short", 10); got != "short" {
		t.Fatalf("compactString(short) = %q, want short", got)
	}
	if got := compactString("abcdef", 3); got != "abc..." {
		t.Fatalf("compactString(ascii) = %q, want abc...", got)
	}
	// Multibyte runes must be truncated on a rune boundary, not a byte
	// boundary, so the result stays valid UTF-8. "界" is a 3-byte rune; a
	// byte-slice at length 4 would split it and produce invalid UTF-8.
	multibyte := strings.Repeat("界", 10)
	got := compactString(multibyte, 4)
	if !utf8.ValidString(got) {
		t.Fatalf("compactString(multibyte) produced invalid UTF-8: %q", got)
	}
	want := strings.Repeat("界", 4) + "..."
	if got != want {
		t.Fatalf("compactString(multibyte) = %q, want %q", got, want)
	}
}

func TestMergeAppConfigFillsDefaults(t *testing.T) {
	config := mergeAppConfig(AppConfig{})
	if config.Version != 1 {
		t.Fatalf("version = %d, want 1", config.Version)
	}
	if config.Providers.Ollama.BaseURL != defaultOllamaBaseURL {
		t.Fatalf("baseURL = %q", config.Providers.Ollama.BaseURL)
	}
	if config.Storage.History == "" {
		t.Fatal("history storage should default")
	}
	if config.Providers.Ollama.Models.Harness != config.Providers.Ollama.Models.Primary {
		t.Fatalf("tools model = %q, want chat default %q", config.Providers.Ollama.Models.Harness, config.Providers.Ollama.Models.Primary)
	}
	if config.Prompts.System == "" {
		t.Fatal("system prompt should default")
	}
	if config.Generation.Image.AspectRatio != defaultImageAspectRatio || config.Generation.Image.SizePreset != defaultImageSizePreset || config.Generation.Image.Steps != 24 {
		t.Fatalf("image generation defaults = %+v", config.Generation.Image)
	}
	if config.Generation.Video.Duration != defaultFalVideoDuration || config.Generation.Video.AspectRatio != defaultFalVideoAspectRatio {
		t.Fatalf("video generation defaults = %+v, want %s / %s", config.Generation.Video, defaultFalVideoDuration, defaultFalVideoAspectRatio)
	}
	// Resolution's default is deliberately empty — "let the model choose", the
	// pre-setting behavior — so an unset config must not grow a tier here.
	if config.Generation.Video.Resolution != "" {
		t.Fatalf("video generation resolution default = %q, want empty (model chooses)", config.Generation.Video.Resolution)
	}
	if config.Providers.Ollama.NumCtx != defaultOllamaNumCtx {
		t.Fatalf("numCtx = %d, want default %d", config.Providers.Ollama.NumCtx, defaultOllamaNumCtx)
	}
	if config.Tools.Filesystem.Root == "" {
		t.Fatal("filesystem tool root should default")
	}
	if config.Tools.Filesystem.MaxOutputBytes <= 0 {
		t.Fatal("filesystem tool output limit should default")
	}
	if config.Tools.Filesystem.TimeoutMS <= 0 {
		t.Fatal("filesystem tool timeout should default")
	}
}

func TestMergeAppConfigDefaultsPrimaryProviderToOllama(t *testing.T) {
	merged := mergeAppConfig(AppConfig{})
	if merged.Models.PrimaryProvider != "ollama" {
		t.Fatalf("Models.PrimaryProvider = %q, want ollama", merged.Models.PrimaryProvider)
	}
	if merged.Providers.OpenRouter.Enabled {
		t.Fatalf("Providers.OpenRouter.Enabled = true, want false by default")
	}
}

func TestMergeAppConfigPreservesExplicitPrimaryProvider(t *testing.T) {
	merged := mergeAppConfig(AppConfig{
		Models: ConfigModels{PrimaryProvider: "openrouter"},
		Providers: ConfigProviders{
			OpenRouter: ConfigOpenRouter{Enabled: true, Primary: "anthropic/claude-3.5-sonnet"},
		},
	})
	if merged.Models.PrimaryProvider != "openrouter" {
		t.Fatalf("Models.PrimaryProvider = %q, want openrouter", merged.Models.PrimaryProvider)
	}
	if merged.Providers.OpenRouter.Primary != "anthropic/claude-3.5-sonnet" {
		t.Fatalf("Providers.OpenRouter.Primary = %q, want preserved value", merged.Providers.OpenRouter.Primary)
	}
}

func TestResolvedPrimaryModelAndProviderOllama(t *testing.T) {
	app := NewApp()
	config := defaultAppConfig()
	model, provider := app.resolvedPrimaryModelAndProvider(config)
	if provider != "ollama" || model != config.Providers.Ollama.Models.Primary {
		t.Fatalf("resolvedPrimaryModelAndProvider = (%q, %q), want (%q, ollama)", model, provider, config.Providers.Ollama.Models.Primary)
	}
}

func TestResolvedPrimaryModelAndProviderOpenRouter(t *testing.T) {
	app := NewApp()
	config := defaultAppConfig()
	config.Models.PrimaryProvider = "openrouter"
	config.Providers.OpenRouter.Primary = "anthropic/claude-3.5-sonnet"
	model, provider := app.resolvedPrimaryModelAndProvider(config)
	if provider != "openrouter" || model != "anthropic/claude-3.5-sonnet" {
		t.Fatalf("resolvedPrimaryModelAndProvider = (%q, %q), want (anthropic/claude-3.5-sonnet, openrouter)", model, provider)
	}
}

func TestResolvedPrimaryModelAndProviderNormalizesUnknownProvider(t *testing.T) {
	app := NewApp()
	config := defaultAppConfig()
	config.Models.PrimaryProvider = "some-unrecognized-provider"
	model, provider := app.resolvedPrimaryModelAndProvider(config)
	if provider != "ollama" || model != config.Providers.Ollama.Models.Primary {
		t.Fatalf("resolvedPrimaryModelAndProvider = (%q, %q), want (%q, ollama)", model, provider, config.Providers.Ollama.Models.Primary)
	}
}

func TestMergeAppConfigDefaultsHarnessModelToPrimaryModel(t *testing.T) {
	merged := mergeAppConfig(AppConfig{
		Providers: ConfigProviders{Ollama: ConfigOllama{
			Models: ConfigOllamaModels{Primary: "chat-model"},
		}},
	})
	if merged.Providers.Ollama.Models.Harness != "chat-model" {
		t.Fatalf("harness model = %q, want primary model fallback", merged.Providers.Ollama.Models.Harness)
	}
}

func TestMergeAppConfigNormalizesOllamaEndpoint(t *testing.T) {
	config := mergeAppConfig(AppConfig{
		Providers: ConfigProviders{
			Ollama: ConfigOllama{
				BaseURL: "localhost:11434/",
				Models: ConfigOllamaModels{
					Primary: "chat-model",
					Harness: "harness-model",
					Image:   "image-model",
				},
			},
		},
		Prompts: ConfigPrompts{
			System: "custom",
		},
		Generation: ConfigGeneration{
			Image: ConfigImageGeneration{Width: 512, Height: 512, Steps: 8},
		},
		UI: ConfigUI{Mode: "image"},
	})
	if config.Providers.Ollama.BaseURL != "http://localhost:11434" {
		t.Fatalf("baseURL = %q", config.Providers.Ollama.BaseURL)
	}
	if config.UI.Mode != "chat" {
		t.Fatalf("mode = %q, want chat", config.UI.Mode)
	}
	if config.Providers.Ollama.Models.Harness != "harness-model" {
		t.Fatalf("tools model = %q", config.Providers.Ollama.Models.Harness)
	}
}

// TestLegacyImageSizePreset covers the one-time migration of legacy config.json
// width/height values onto the closest resolution tier by long edge.
func TestLegacyImageSizePreset(t *testing.T) {
	cases := []struct {
		name       string
		width      int
		height     int
		wantPreset string
	}{
		{"empty stays empty", 0, 0, ""},
		{"only width set", 1024, 0, "1k"},
		{"only height set", 0, 1024, "1k"},
		{"1k boundary", 1024, 1024, "1k"},
		{"1k/2k tie rounds down", 1536, 1536, "1k"},
		{"just above tie", 1537, 1537, "2k"},
		{"2k boundary exact", 2048, 2048, "2k"},
		{"2k/4k midrange", 2560, 1440, "2k"},
		{"4k far above", 4096, 4096, "4k"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := legacyImageSizePreset(tc.width, tc.height); got != tc.wantPreset {
				t.Errorf("legacyImageSizePreset(%d, %d) = %q, want %q", tc.width, tc.height, got, tc.wantPreset)
			}
		})
	}
}

// TestMergeAppConfigMigratesLegacyImagePixels confirms mergeAppConfig folds
// legacy width/height into the SizePreset tier, migrates the pre-tier preset
// vocabulary (draft/standard/high/high+) onto tiers, leaves an explicit tier
// alone, and defaults the field when nothing is present.
func TestMergeAppConfigMigratesLegacyImagePixels(t *testing.T) {
	// Legacy config with pixel dimensions but no preset/ratio → migrated.
	migrated := mergeAppConfig(AppConfig{Generation: ConfigGeneration{
		Image: ConfigImageGeneration{Width: 2048, Height: 1024, Steps: 8},
	}})
	if migrated.Generation.Image.SizePreset != "2k" {
		t.Errorf("legacy width/height migration: SizePreset = %q, want 2k", migrated.Generation.Image.SizePreset)
	}
	if migrated.Generation.Image.AspectRatio != defaultImageAspectRatio {
		t.Errorf("legacy ratio fallback: AspectRatio = %q, want %q", migrated.Generation.Image.AspectRatio, defaultImageAspectRatio)
	}
	if migrated.Generation.Image.Steps != 8 {
		t.Errorf("explicit steps clobbered: Steps = %d, want 8", migrated.Generation.Image.Steps)
	}

	// An explicit tier is honored and not clobbered by legacy width/height.
	kept := mergeAppConfig(AppConfig{Generation: ConfigGeneration{
		Image: ConfigImageGeneration{SizePreset: "4k", AspectRatio: "16:9", Width: 4096, Height: 4096},
	}})
	if kept.Generation.Image.SizePreset != "4k" {
		t.Errorf("explicit preset clobbered: SizePreset = %q, want 4k", kept.Generation.Image.SizePreset)
	}
	if kept.Generation.Image.AspectRatio != "16:9" {
		t.Errorf("explicit ratio clobbered: AspectRatio = %q, want 16:9", kept.Generation.Image.AspectRatio)
	}

	// Pre-tier preset names map onto the nearest tier so old configs keep
	// working without a Settings visit.
	for legacy, want := range map[string]string{
		"draft":    "1k",
		"standard": "1k",
		"high":     "2k",
		"high+":    "2k",
	} {
		got := mergeAppConfig(AppConfig{Generation: ConfigGeneration{
			Image: ConfigImageGeneration{SizePreset: legacy},
		}}).Generation.Image.SizePreset
		if got != want {
			t.Errorf("legacy preset %q migrated to %q, want %q", legacy, got, want)
		}
	}

	// Empty image config → all defaults applied.
	empty := mergeAppConfig(AppConfig{})
	if empty.Generation.Image.SizePreset != defaultImageSizePreset || empty.Generation.Image.AspectRatio != defaultImageAspectRatio || empty.Generation.Image.Steps != 24 {
		t.Errorf("empty image defaults = %+v", empty.Generation.Image)
	}
}

// TestImageSizePresetLongEdge covers the tier → long-edge budget mapping.
// An unknown tier falls back to the 1K long edge.
func TestImageSizePresetLongEdge(t *testing.T) {
	cases := []struct {
		preset   string
		wantLong int
	}{
		{"1k", 1024},
		{"2k", 2048},
		{"4k", 4096},
		{"1K", 1024}, // case-insensitive
		{" 2k ", 2048},
		{"", 1024},      // empty → default fallback
		{"bogus", 1024}, // unknown → default fallback
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q", tc.preset), func(t *testing.T) {
			if got := imageSizePresetLongEdge(tc.preset); got != tc.wantLong {
				t.Errorf("imageSizePresetLongEdge(%q) = %d, want %d", tc.preset, got, tc.wantLong)
			}
		})
	}
}

// TestImageSizeForPresetAndRatio covers the composition of tier + ratio into
// concrete pixels. Spot-checks a few combos and the unknown-ratio fallback.
func TestImageSizeForPresetAndRatio(t *testing.T) {
	// 2k at 1:1 → 2048×2048 (already a multiple of 16).
	w, h := imageSizeForPresetAndRatio("2k", "1:1")
	if w != 2048 || h != 2048 {
		t.Errorf("(2k,1:1) = %dx%d, want 2048x2048", w, h)
	}
	// 1k at 16:9 → long edge 1024, short edge ~576 (multiple of 16).
	w, h = imageSizeForPresetAndRatio("1k", "16:9")
	if w <= h || w != 1024 {
		t.Errorf("(1k,16:9) = %dx%d, want landscape with long edge 1024", w, h)
	}
	if h%16 != 0 {
		t.Errorf("(1k,16:9) short edge %d not a multiple of 16", h)
	}
	// 21:9 cinematic — landscape, long edge wins.
	w, h = imageSizeForPresetAndRatio("4k", "21:9")
	if w <= h {
		t.Errorf("(4k,21:9) = %dx%d, want landscape (cinematic ultrawide)", w, h)
	}
	if w != 4096 {
		t.Errorf("(4k,21:9) long edge = %d, want 4096", w)
	}
	// 3:2 photographic — landscape.
	w, h = imageSizeForPresetAndRatio("2k", "3:2")
	if w <= h {
		t.Errorf("(2k,3:2) = %dx%d, want landscape (3:2)", w, h)
	}
	// 2:3 portrait.
	w, h = imageSizeForPresetAndRatio("2k", "2:3")
	if w >= h {
		t.Errorf("(2k,2:3) = %dx%d, want portrait (2:3)", w, h)
	}
	// Unknown ratio → square at the tier long edge (never a zero dimension).
	w, h = imageSizeForPresetAndRatio("2k", "totally-bogus")
	if w != 2048 || h != 2048 {
		t.Errorf("(2k,bogus) = %dx%d, want 2048x2048 fallback", w, h)
	}
	// Empty ratio → configured default (1:1) applied, not a crash.
	w, h = imageSizeForPresetAndRatio("2k", "")
	if w != 2048 || h != 2048 {
		t.Errorf("(2k,empty) = %dx%d, want 2048x2048", w, h)
	}
}

func TestMergeStorageConfigExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	storage := mergeStorageConfig(ConfigStorage{Root: "~/.atelier"}, defaultAppConfig().Storage)
	if storage.Root != filepath.Join(home, ".atelier") {
		t.Fatalf("root = %q", storage.Root)
	}
	if storage.History != filepath.Join(home, ".atelier", "history") {
		t.Fatalf("history = %q", storage.History)
	}
}

func TestDefaultDocumentsRootUsesHomeDocuments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", "")
	// ~/Documents is the default regardless of XDG_DOCUMENTS_DIR: the default
	// workspace is intentionally predictable and not environment-driven.
	t.Setenv("XDG_DOCUMENTS_DIR", filepath.Join(home, "should-be-ignored"))

	if got := defaultDocumentsRoot(); got != filepath.Join(home, "Documents") {
		t.Fatalf("defaultDocumentsRoot = %q, want home Documents", got)
	}
	config := mergeAppConfig(AppConfig{})
	if config.Tools.Filesystem.Root != filepath.Join(home, "Documents") {
		t.Fatalf("filesystem root = %q, want Documents default", config.Tools.Filesystem.Root)
	}
}

func TestFilesystemToolRunCommandCapturesOutput(t *testing.T) {
	root := t.TempDir()
	tool := newFilesystemToolLayer(ConfigFilesystemTool{
		Root:           root,
		MaxOutputBytes: 1024,
		TimeoutMS:      1000,
	})

	result, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "/bin/echo",
		Args:    []string{"hello atelier"},
	})
	if err != nil {
		t.Fatalf("RunCommand returned error: %v", err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit code = %d, stderr = %q", result.ExitCode, result.Stderr)
	}
	if strings.TrimSpace(result.Stdout) != "hello atelier" {
		t.Fatalf("stdout = %q", result.Stdout)
	}
	if result.Cwd != root {
		t.Fatalf("cwd = %q, want %q", result.Cwd, root)
	}
}

func TestFilesystemToolRejectsCwdOutsideRoot(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "/bin/echo",
		Cwd:     "/",
	})
	if err == nil {
		t.Fatal("RunCommand should reject cwd outside root")
	}
}

func TestFilesystemToolTruncatesCommandOutput(t *testing.T) {
	root := t.TempDir()
	tool := newFilesystemToolLayer(ConfigFilesystemTool{
		Root:           root,
		MaxOutputBytes: 4,
		TimeoutMS:      1000,
	})

	result, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "/bin/echo",
		Args:    []string{"abcdef"},
	})
	if err != nil {
		t.Fatalf("RunCommand returned error: %v", err)
	}
	if !result.Truncated {
		t.Fatal("result should be marked truncated")
	}
	if result.Stdout != "abcd" {
		t.Fatalf("stdout = %q, want truncated output", result.Stdout)
	}
}

func TestFilesystemToolTreatsProcessExitAsCommandResult(t *testing.T) {
	if _, err := exec.LookPath("false"); err != nil {
		t.Skip("false is not available")
	}
	tool := newFilesystemToolLayer(ConfigFilesystemTool{
		Root:            t.TempDir(),
		AllowedCommands: []string{"false"},
	})

	result, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "false",
	})
	if err != nil {
		t.Fatalf("RunCommand returned error: %v", err)
	}
	if result.ExitCode != 1 || result.Error != "" {
		t.Fatalf("result = %+v, want process exit code without tool error", result)
	}
}

func TestFilesystemToolRejectsCommandOutsideAllowlist(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "sh",
		Args:    []string{"-c", "echo nope"},
	})
	if err == nil {
		t.Fatal("RunCommand should reject commands outside the allowlist")
	}
}

func TestFilesystemToolRejectsSpoofedAbsoluteAllowedCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable path semantics differ on Windows")
	}
	root := t.TempDir()
	fakeEcho := filepath.Join(root, "echo")
	if err := os.WriteFile(fakeEcho, []byte("#!/bin/sh\necho spoofed\n"), 0755); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: root})

	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{Command: fakeEcho})
	if err == nil {
		t.Fatal("RunCommand should reject absolute paths that spoof allowed command names")
	}
}

func TestFilesystemToolRejectsCommandAbsolutePathArgOutsideRoot(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})

	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "cat",
		Args:    []string{outside},
	})
	if err == nil {
		t.Fatal("RunCommand should reject path arguments outside root")
	}
}

func TestFilesystemToolRejectsCommandSymlinkArgOutsideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "secret-link.txt")); err != nil {
		t.Fatalf("Symlink returned error: %v", err)
	}
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: root})

	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "cat",
		Args:    []string{"secret-link.txt"},
	})
	if err == nil {
		t.Fatal("RunCommand should reject symlink path arguments outside root")
	}
}

func TestFilesystemToolRejectsRecursiveDelete(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "rm",
		Args:    []string{"-rf", "anything"},
	})
	if err == nil {
		t.Fatal("RunCommand should reject recursive delete")
	}
}

func TestFilesystemToolRejectsFindExecAndWritePrimaries(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	for _, args := range [][]string{
		{".", "-ok", "echo", "{}", ";"},
		{".", "-okdir", "echo", "{}", ";"},
		{".", "-fprint", "out.txt"},
	} {
		_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
			Command: "find",
			Args:    args,
		})
		if err == nil {
			t.Fatalf("RunCommand should reject find args %v", args)
		}
	}
}

func TestFilesystemToolRejectsRipgrepPreprocessor(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "rg",
		Args:    []string{"--pre", "cat", "needle"},
	})
	if err == nil {
		t.Fatal("RunCommand should reject rg --pre")
	}
}

func TestFilesystemToolRejectsCommandEnvOverrides(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "pwd",
		Env:     map[string]string{"RG_CONFIG_PATH": "/tmp/atelier-rg-config"},
	})
	if err == nil {
		t.Fatal("RunCommand should reject env overrides")
	}
}

func TestFilesystemToolRejectsPatternFileOutsideRoot(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "patterns.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})

	_, err := tool.RunCommand(context.Background(), ToolCommandRequest{
		Command: "rg",
		Args:    []string{"-f", outside},
	})
	if err == nil {
		t.Fatal("RunCommand should reject pattern files outside root")
	}
}

func TestFilesystemToolClampsCommandOutputLimit(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{
		Root:           t.TempDir(),
		MaxOutputBytes: maxToolOutputBytes * 10,
	})
	if got := tool.outputLimit(); got != maxToolOutputBytes {
		t.Fatalf("outputLimit = %d, want cap %d", got, maxToolOutputBytes)
	}
}

func TestBuildToolEnvStripsRiskyEnvironment(t *testing.T) {
	t.Setenv("RG_CONFIG_PATH", "/tmp/atelier-rg-config")
	t.Setenv("ATELIER_SECRET", "nope")
	t.Setenv("PATH", "/bin")

	env := strings.Join(buildToolEnv(), "\n")
	if strings.Contains(env, "RG_CONFIG_PATH=") {
		t.Fatal("buildToolEnv should strip RG_CONFIG_PATH")
	}
	if strings.Contains(env, "ATELIER_SECRET=") {
		t.Fatal("buildToolEnv should strip arbitrary env vars")
	}
	if !strings.Contains(env, "PATH=/bin") {
		t.Fatal("buildToolEnv should preserve PATH")
	}
}

func TestFormatCommandSummaryQuotesArguments(t *testing.T) {
	got := formatCommandSummary([]string{"echo", "hello atelier", "line\nbreak"})
	want := `"echo" "hello atelier" "line\nbreak"`
	if got != want {
		t.Fatalf("formatCommandSummary = %q, want %q", got, want)
	}
}

func TestFilesystemToolReadWriteAndListFiles(t *testing.T) {
	root := t.TempDir()
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: root})

	writeResult, err := tool.WriteFile(ToolFileWriteRequest{
		Path:    "notes/todo.txt",
		Content: "ship tools",
	})
	if err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if writeResult.Bytes != len("ship tools") {
		t.Fatalf("written bytes = %d", writeResult.Bytes)
	}

	readResult, err := tool.ReadFile(ToolFileReadRequest{Path: "notes/todo.txt"})
	if err != nil {
		t.Fatalf("ReadFile returned error: %v", err)
	}
	if readResult.Content != "ship tools" {
		t.Fatalf("content = %q", readResult.Content)
	}

	listResult, err := tool.ListFiles(ToolFileListRequest{Path: "notes"})
	if err != nil {
		t.Fatalf("ListFiles returned error: %v", err)
	}
	if len(listResult.Entries) != 1 || listResult.Entries[0].Name != "todo.txt" {
		t.Fatalf("entries = %+v", listResult.Entries)
	}
}

func TestFilesystemToolRejectsFileOutsideRoot(t *testing.T) {
	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: t.TempDir()})
	_, err := tool.WriteFile(ToolFileWriteRequest{
		Path:    "../outside.txt",
		Content: "nope",
	})
	if err == nil {
		t.Fatal("WriteFile should reject paths outside root")
	}
}

func TestFilesystemToolRejectsReadThroughSymlinkOutsideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "secret-link.txt")); err != nil {
		t.Fatalf("Symlink returned error: %v", err)
	}

	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: root})
	_, err := tool.ReadFile(ToolFileReadRequest{Path: "secret-link.txt"})
	if err == nil {
		t.Fatal("ReadFile should reject symlinks outside root")
	}
}

func TestFilesystemToolRejectsWriteThroughSymlinkOutsideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "secret-link.txt")); err != nil {
		t.Fatalf("Symlink returned error: %v", err)
	}

	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: root})
	_, err := tool.WriteFile(ToolFileWriteRequest{Path: "secret-link.txt", Content: "changed", Overwrite: true})
	if err == nil {
		t.Fatal("WriteFile should reject symlink targets outside root")
	}
	content, readErr := os.ReadFile(secret)
	if readErr != nil {
		t.Fatalf("ReadFile returned error: %v", readErr)
	}
	if string(content) != "secret" {
		t.Fatalf("outside file = %q, want unchanged", string(content))
	}
}

func TestFilesystemToolRejectsWriteUnderSymlinkedDirectoryOutsideRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "outside-dir")); err != nil {
		t.Fatalf("Symlink returned error: %v", err)
	}

	tool := newFilesystemToolLayer(ConfigFilesystemTool{Root: root})
	_, err := tool.WriteFile(ToolFileWriteRequest{Path: "outside-dir/new.txt", Content: "nope"})
	if err == nil {
		t.Fatal("WriteFile should reject writes under symlinked directories outside root")
	}
	if _, statErr := os.Stat(filepath.Join(outside, "new.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("outside file was created, stat err = %v", statErr)
	}
}

func TestToolGatewayDeniesWriteFileBeforeExecution(t *testing.T) {
	root := t.TempDir()
	var permissionEvent ToolPermissionRequestEvent
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools:    newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{Root: root}}}),
		permissionRequester: func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionEvent = event
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "write_file",
		Call: HarnessToolCall{
			Name:    "write_file",
			Path:    "blocked.txt",
			Content: "nope",
		},
		RequestID:      "request-1",
		ConversationID: "conversation-1",
		Source:         "test",
	})
	if result.Status != "denied" {
		t.Fatalf("gateway result = %+v, want denied", result)
	}
	if permissionEvent.ToolName != "write_file" || permissionEvent.RequestID != "request-1" || permissionEvent.ConversationID != "conversation-1" {
		t.Fatalf("permission event = %+v, want write_file request metadata", permissionEvent)
	}
	if _, err := os.Stat(filepath.Join(root, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked write touched disk, stat err = %v", err)
	}
}

func TestToolGatewayDoesNotRequestPermissionForReadFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "status.txt"), []byte("green"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	permissionCalled := false
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools:    newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{Root: root}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionCalled = true
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "read_file",
		Call: HarnessToolCall{Name: "read_file", Path: "status.txt"},
	})
	if result.Status != "completed" {
		t.Fatalf("gateway result = %+v, want completed", result)
	}
	if permissionCalled {
		t.Fatal("read_file should not request permission")
	}
	output, ok := result.Result.(ToolFileReadResult)
	if !ok || output.Content != "green" {
		t.Fatalf("read result = %+v, want file content", result.Result)
	}
}

func TestToolGatewayDoesNotRequestPermissionForReadOnlyCommand(t *testing.T) {
	root := t.TempDir()
	permissionCalled := false
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools: newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{
			Root:            root,
			AllowedCommands: []string{"pwd"},
		}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionCalled = true
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "run_command",
		Call: HarnessToolCall{Name: "run_command", Command: "pwd"},
	})
	if result.Status != "completed" {
		t.Fatalf("gateway result = %+v, want completed", result)
	}
	if permissionCalled {
		t.Fatal("read-only run_command should not request permission")
	}
	output, ok := result.Result.(ToolCommandResult)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks returned error: %v", err)
	}
	realStdout, err := filepath.EvalSymlinks(strings.TrimSpace(output.Stdout))
	if err != nil {
		t.Fatalf("EvalSymlinks returned error: %v", err)
	}
	if !ok || output.ExitCode != 0 || realStdout != realRoot {
		t.Fatalf("command result = %+v, want pwd output", result.Result)
	}
}

func TestToolGatewayTreatsProcessExitAsCompletedCommandResult(t *testing.T) {
	if _, err := exec.LookPath("false"); err != nil {
		t.Skip("false is not available")
	}
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools: newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{
			Root:            t.TempDir(),
			AllowedCommands: []string{"false"},
		}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "run_command",
		Call: HarnessToolCall{Name: "run_command", Command: "false"},
	})
	if result.Status != "completed" || result.Error != "" || result.Summary != "command exited with code 1" {
		t.Fatalf("gateway result = %+v, want completed command result", result)
	}
}

func TestToolGatewayTreatsSpawnFailureAsFailedToolResult(t *testing.T) {
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools: newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{
			Root:            t.TempDir(),
			AllowedCommands: []string{"atelier-command-that-does-not-exist"},
		}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "run_command",
		Call: HarnessToolCall{Name: "run_command", Command: "atelier-command-that-does-not-exist"},
	})
	if result.Status != "failed" || result.Error == "" {
		t.Fatalf("gateway result = %+v, want failed spawn error", result)
	}
}

func TestRunCommandPermissionClassifierTreatsRipgrepAsReadOnly(t *testing.T) {
	call := HarnessToolCall{Name: "run_command", Command: "rg", Args: []string{"-n", "Atelier", "."}}
	if !isReadOnlyCommandCall(call) {
		t.Fatalf("isReadOnlyCommandCall(%+v) = false, want true", call)
	}
	call.Args = []string{"--pre", "cat", "Atelier"}
	if isReadOnlyCommandCall(call) {
		t.Fatalf("isReadOnlyCommandCall(%+v) = true, want false", call)
	}
}

func TestToolGatewayRequestsPermissionForCustomCommand(t *testing.T) {
	permissionCalled := false
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools: newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{
			Root:            t.TempDir(),
			AllowedCommands: []string{"git"},
		}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionCalled = true
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "run_command",
		Call: HarnessToolCall{Name: "run_command", Command: "git", Args: []string{"status"}},
	})
	if result.Status != "denied" {
		t.Fatalf("gateway result = %+v, want denied", result)
	}
	if !permissionCalled {
		t.Fatal("custom run_command should request permission")
	}
}

func TestToolGatewayRunsUnlistedCommandWithLongFlagValue(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	commandPath := filepath.Join(bin, "notesctl")
	if err := os.WriteFile(commandPath, []byte("#!/bin/sh\nprintf 'stored via notesctl\\n'\n"), 0755); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	permissionCalled := false
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools: newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{
			Root:            root,
			AllowedCommands: []string{"cat"},
		}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionCalled = true
			return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "run_command",
		Call: HarnessToolCall{Name: "run_command", Command: "notesctl", Args: []string{"post", "--content", "A URL like http://example.test/path should not be treated as a local path.", "--wait"}},
	})
	if result.Status != "completed" || result.Error != "" {
		t.Fatalf("gateway result = %+v, want completed unlisted command", result)
	}
	if !permissionCalled {
		t.Fatal("unlisted command should request permission")
	}
	output := result.Result.(ToolCommandResult)
	if strings.TrimSpace(output.Stdout) != "stored via notesctl" {
		t.Fatalf("command stdout = %q, want fake command output", output.Stdout)
	}
}

func TestDefaultCommandToolTimeoutIsThreeMinutes(t *testing.T) {
	if defaultToolTimeoutMS != 3*60*1000 {
		t.Fatalf("defaultToolTimeoutMS = %d, want 180000", defaultToolTimeoutMS)
	}
	if got := defaultAppConfig().Tools.Filesystem.TimeoutMS; got != defaultToolTimeoutMS {
		t.Fatalf("default config timeout = %d, want %d", got, defaultToolTimeoutMS)
	}
}

func TestToolGatewayDeniesUnlistedCommandWithoutPermission(t *testing.T) {
	root := t.TempDir()
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools: newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{
			Root:            root,
			AllowedCommands: []string{"cat"},
		}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "run_command",
		Call: HarnessToolCall{Name: "run_command", Command: "notesctl", Args: []string{"post", "--content", "hello", "--wait"}},
	})
	if result.Status != "denied" {
		t.Fatalf("gateway result = %+v, want denied unlisted command", result)
	}
}

func TestToolGatewayExecutesToolFromSuppliedRegistry(t *testing.T) {
	gateway := ToolGateway{
		registry: newHarnessToolRegistry([]HarnessToolDefinition{
			{
				Name:        "skill_echo",
				Title:       "Skill echo",
				Description: "Test-only skill-backed tool.",
				Example:     `{"name":"skill_echo","content":"hello"}`,
				Risk:        HarnessToolRiskRead,
				Execute: func(_ context.Context, _ HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
					return ToolFileReadResult{Path: "skill", Content: call.Content, Bytes: len(call.Content)}, "echoed skill content", nil
				},
				Activity: func(result HarnessToolResult) HarnessToolActivity {
					activity := defaultHarnessToolActivity(result)
					activity.Path = "skill"
					return activity
				},
			},
		}),
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "skill_echo",
		Call: HarnessToolCall{Name: "skill_echo", Content: "hello from skill"},
	})
	if result.Status != "completed" || result.Summary != "echoed skill content" {
		t.Fatalf("gateway result = %+v, want completed skill tool", result)
	}
	output, ok := result.Result.(ToolFileReadResult)
	if !ok || output.Content != "hello from skill" {
		t.Fatalf("skill output = %+v, want echoed content", result.Result)
	}
}

func TestToolGatewayFailsClosedWithoutPermissionRequester(t *testing.T) {
	root := t.TempDir()
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools:    newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{Root: root}}}),
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "write_file",
		Call: HarnessToolCall{Name: "write_file", Path: "blocked.txt", Content: "nope"},
	})
	if result.Status != "denied" {
		t.Fatalf("gateway result = %+v, want denied when no approver is wired", result)
	}
	if _, err := os.Stat(filepath.Join(root, "blocked.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked write touched disk, stat err = %v", err)
	}
}

func TestToolGatewayRejectsEmptyToolName(t *testing.T) {
	gateway := ToolGateway{
		registry: filesystemToolRegistry(),
		tools:    newHarnessToolExecutionContext(AppConfig{Tools: ConfigTools{Filesystem: ConfigFilesystemTool{Root: t.TempDir()}}}),
		permissionRequester: func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
			return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
		},
	}

	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Call: HarnessToolCall{Command: "rm", Args: []string{"-rf", "."}},
	})
	if result.Status != "failed" || result.Error != "tool name is required" {
		t.Fatalf("gateway result = %+v, want failed empty tool name", result)
	}
}

func TestRequestToolPermissionFailsClosedWithoutUI(t *testing.T) {
	app := NewApp()
	if decision := app.requestToolPermission(context.Background(), ToolPermissionRequestEvent{Summary: "Run command"}); decision.Approved {
		t.Fatal("requestToolPermission approved without an attached UI, want fail closed")
	}
}

func TestResolveToolPermissionSignalsDecision(t *testing.T) {
	app := NewApp()
	response := make(chan bool, 1)
	app.permissionsMu.Lock()
	app.permissions["permission-1"] = response
	app.permissionsMu.Unlock()

	if err := app.ResolveToolPermission("permission-1", true); err != nil {
		t.Fatalf("ResolveToolPermission returned error: %v", err)
	}
	select {
	case approved := <-response:
		if !approved {
			t.Fatal("permission decision = false, want true")
		}
	case <-time.After(time.Second):
		t.Fatal("permission decision was not signaled")
	}
	app.permissionsMu.Lock()
	_, exists := app.permissions["permission-1"]
	app.permissionsMu.Unlock()
	if exists {
		t.Fatal("permission should be removed after decision")
	}
}

func TestResolveToolPermissionRejectsMissingRequest(t *testing.T) {
	app := NewApp()
	if err := app.ResolveToolPermission("missing", true); err == nil {
		t.Fatal("ResolveToolPermission should reject missing request")
	}
}

func TestParseHarnessToolPlanAcceptsNoToolDecision(t *testing.T) {
	plan, errors := parseHarnessToolPlan("```json\n{\"brief\":\"Answer from conversation.\",\"needsTools\":false,\"reason\":\"No filesystem context is needed.\",\"toolCalls\":[]}\n```")
	if len(errors) > 0 {
		t.Fatalf("validation errors = %+v", errors)
	}
	if plan.NeedsTools {
		t.Fatal("needsTools = true, want false")
	}
	if len(plan.ToolCalls) != 0 {
		t.Fatalf("toolCalls = %+v, want empty", plan.ToolCalls)
	}
}

func TestParseHarnessToolPlanAcceptsToolDecision(t *testing.T) {
	plan, errors := parseHarnessToolPlan("```json\n{\"brief\":\"Read status.\",\"needsTools\":true,\"reason\":\"Need current file contents.\",\"toolCalls\":[{\"name\":\"read_file\",\"path\":\"status.txt\",\"maxBytes\":20000}]}\n```")
	if len(errors) > 0 {
		t.Fatalf("validation errors = %+v", errors)
	}
	if !plan.NeedsTools || len(plan.ToolCalls) != 1 {
		t.Fatalf("plan = %+v, want one tool call", plan)
	}
	if plan.ToolCalls[0].Name != "read_file" || plan.ToolCalls[0].Path != "status.txt" {
		t.Fatalf("tool call = %+v", plan.ToolCalls[0])
	}
}

func TestParseHarnessToolPlanAcceptsBareStructuredOutput(t *testing.T) {
	plan, errors := parseHarnessToolPlan(`{"brief":"Read status.","needsTools":true,"reason":"Need current file contents.","toolCalls":[{"name":"read_file","path":"status.txt"}]}`)
	if len(errors) > 0 {
		t.Fatalf("validation errors = %+v", errors)
	}
	if !plan.NeedsTools || len(plan.ToolCalls) != 1 {
		t.Fatalf("plan = %+v, want one tool call", plan)
	}
	if plan.ToolCalls[0].Name != "read_file" || plan.ToolCalls[0].Path != "status.txt" {
		t.Fatalf("tool call = %+v", plan.ToolCalls[0])
	}
}

func TestParseHarnessToolPlanRejectsProse(t *testing.T) {
	_, errors := parseHarnessToolPlan("Plan: Call notesctl post --content hello, then report success.")
	if !containsSubstring(errors, "plan JSON could not be parsed") {
		t.Fatalf("validation errors = %+v, want parse failure", errors)
	}
}

func TestStripJSONFenceHandlesFencedAndBareContent(t *testing.T) {
	bare := `{"brief":"x"}`
	if got := stripJSONFence(bare); got != bare {
		t.Fatalf("stripJSONFence(bare) = %q, want unchanged", got)
	}
	if got := stripJSONFence("```json\n" + bare + "\n```"); got != bare {
		t.Fatalf("stripJSONFence(fenced) = %q, want %q", got, bare)
	}
	if got := stripJSONFence("```\n" + bare + "\n```"); got != bare {
		t.Fatalf("stripJSONFence(plain fence) = %q, want %q", got, bare)
	}
}

func TestTruncateChatHistoryKeepsNewestAndMarksOmission(t *testing.T) {
	messages := []ChatMessage{
		{Role: "user", Content: strings.Repeat("a", 400)},
		{Role: "assistant", Content: strings.Repeat("b", 400)},
		{Role: "user", Content: strings.Repeat("c", 400)},
	}

	unchanged := truncateChatHistory(messages, 2000)
	if len(unchanged) != 3 || strings.Contains(unchanged[0].Content, contextOmittedMarker) {
		t.Fatalf("under-budget history = %+v, want unchanged", unchanged)
	}

	truncated := truncateChatHistory(messages, 900)
	if len(truncated) != 2 {
		t.Fatalf("truncated history length = %d, want oldest message dropped", len(truncated))
	}
	if !strings.HasPrefix(truncated[0].Content, contextOmittedMarker) {
		t.Fatalf("oldest kept message = %q, want omission marker prefix", truncated[0].Content)
	}
	if !strings.HasSuffix(truncated[1].Content, "c") || len(truncated[1].Content) != 400 {
		t.Fatalf("newest message = %q, want untouched", truncated[1].Content)
	}

	single := truncateChatHistory([]ChatMessage{{Role: "user", Content: strings.Repeat("d", 5000)}}, 900)
	if len(single) != 1 || strings.Contains(single[0].Content, contextOmittedMarker) {
		t.Fatalf("single oversized message = %+v, want kept without marker", single)
	}
}

// TestTruncateChatHistoryKeepsLatestUserRequest is the regression for a
// recorded failure: a planning round's newest messages are the planner's own
// plan echo and the tool results, so a budget too small for both cut the
// request first — in that case every round-2 planning call saw one tool result
// and nothing else. The kept window now never starts after the request.
func TestTruncateChatHistoryKeepsLatestUserRequest(t *testing.T) {
	// A recorded turn at its sizes: ten earlier messages, the request, a
	// strict-mode plan echo, one small tool result, and the 2,048-character
	// floor the 16,384-token num_ctx left for all of it.
	history := make([]ChatMessage, 0, 13)
	for i := 0; i < 10; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		history = append(history, ChatMessage{Role: role, Content: strings.Repeat("x", 80)})
	}
	request := ChatMessage{Role: "user", Content: "Add 2s silent padding to the end of @aud_1a2b3c4d"}
	plan := ChatMessage{Role: "assistant", Content: "{\"brief\":\"" + strings.Repeat("p", 2400) + "\"}"}
	result := ChatMessage{Role: "tool", Content: `{"name":"pad_audio","status":"failed"}`}
	messages := append(append([]ChatMessage{}, history...), request, plan, result)

	kept := truncateChatHistoryKeeping(messages, 2048, 10)
	if len(kept) != 3 {
		t.Fatalf("kept %d messages, want the request, the plan echo, and the tool result", len(kept))
	}
	if kept[0].Role != "user" || kept[0].Content != contextOmittedMarker+"\n\n"+request.Content {
		t.Fatalf("first kept message = {%s %q}, want the request behind the omission marker", kept[0].Role, kept[0].Content)
	}
	if kept[1].Role != "assistant" || kept[1].Content != plan.Content || kept[2].Role != "tool" || kept[2].Content != result.Content {
		t.Fatalf("kept order = %s/%s/%s, want user → assistant → tool with the round intact", kept[0].Role, kept[1].Role, kept[2].Role)
	}

	// A budget that already opens the window at the request (2,550 holds the
	// request, plan echo, and result, and not one message more) is unchanged
	// by the pin: with or without a request to pin, the same messages survive.
	pinned := truncateChatHistoryKeeping(messages, 2550, 10)
	unpinned := truncateChatHistoryKeeping(messages, 2550, -1)
	if len(pinned) != 3 || len(unpinned) != len(pinned) {
		t.Fatalf("a window opening at the request kept %d pinned / %d unpinned messages, want the same three", len(pinned), len(unpinned))
	}
	for i := range pinned {
		if pinned[i].Role != unpinned[i].Role || pinned[i].Content != unpinned[i].Content {
			t.Fatalf("message %d differs with the pin (%s %q) and without (%s %q)", i, pinned[i].Role, pinned[i].Content, unpinned[i].Role, unpinned[i].Content)
		}
	}

	// The role alone cannot find the request once notes join the stream: a
	// trailing role:"user" evidence note is the newest message, and pinning
	// "the latest user message" by role would pin the note. Callers pass the
	// request's own index for exactly this shape.
	withNote := append(append([]ChatMessage{}, messages...), ChatMessage{Role: "user", Content: strings.Repeat("evidence ", 300)})
	kept = truncateChatHistoryKeeping(withNote, 2048, 10)
	if len(kept) != 4 || kept[0].Role != "user" || !strings.HasPrefix(kept[0].Content, contextOmittedMarker+"\n\n"+request.Content) {
		t.Fatalf("kept %d messages with the request index, want the request through the note", len(kept))
	}
	if byRole := truncateChatHistory(withNote, 2048); len(byRole) != 1 || byRole[0].Role != "user" {
		t.Fatalf("by role alone = %+v — the trailing note reads as the latest user message", byRole)
	}

	// No request in the stream (or none before the cut) keeps the plain walk.
	withoutUser := []ChatMessage{{Role: "assistant", Content: strings.Repeat("a", 1500)}, {Role: "tool", Content: strings.Repeat("t", 1500)}}
	if got := truncateChatHistoryKeeping(withoutUser, 2048, -1); len(got) != 1 || got[0].Role != "tool" {
		t.Fatalf("no request to pin = %+v, want the newest message only", got)
	}
}

// TestHarnessContextTokens pins which window a harness call's history is
// budgeted against: the Ollama num_ctx for the local providers, and the cloud
// floor for OpenRouter — where num_ctx is not the model's window.
func TestHarnessContextTokens(t *testing.T) {
	config := defaultAppConfig()
	config.Providers.Ollama.NumCtx = 8192
	engine := newHarnessEngine(config)
	if got := engine.harnessContextTokens("openrouter"); got != harnessCloudContextTokens {
		t.Fatalf("openrouter window = %d, want the cloud floor %d", got, harnessCloudContextTokens)
	}
	for _, provider := range []string{"ollama", "openai-compatible", "", " openrouter "} {
		want := engine.numCtx()
		if strings.TrimSpace(provider) == "openrouter" {
			want = harnessCloudContextTokens
		}
		if got := engine.harnessContextTokens(provider); got != want {
			t.Fatalf("harnessContextTokens(%q) = %d, want %d", provider, got, want)
		}
	}

	// What each window leaves for the conversation beside a ~53K-character
	// planner prompt: the Ollama budget sits on its floor, the cloud one leaves
	// the whole history room.
	system := strings.Repeat("c", 53026)
	if got := historyBudgetChars(engine.harnessContextTokens("ollama"), system, harnessPlanNumPredict); got != minHistoryBudgetChars {
		t.Fatalf("Ollama planner history budget = %d, want the %d floor", got, minHistoryBudgetChars)
	}
	cloud := historyBudgetChars(engine.harnessContextTokens("openrouter"), system, harnessPlanNumPredict)
	if want := harnessCloudContextTokens*contextCharsPerToken - len(system) - harnessPlanNumPredict*contextCharsPerToken; cloud != want || cloud <= minHistoryBudgetChars {
		t.Fatalf("OpenRouter planner history budget = %d, want %d", cloud, want)
	}
}

func TestToolResultMessagesCapOversizedResults(t *testing.T) {
	huge := HarnessToolResult{
		Name:    "run_command",
		Status:  "completed",
		Summary: "command exited with code 0",
		Result: ToolCommandResult{
			Command: []string{"rg", "-n", "Atelier"},
			Stdout:  strings.Repeat("match line\n", 10000),
		},
	}
	small := HarnessToolResult{Name: "read_file", Status: "completed", Summary: "read 5 bytes", Result: ToolFileReadResult{Path: "a.txt", Content: "green", Bytes: 5}}

	messages := toolResultMessages([]HarnessToolResult{huge, small})
	if len(messages) != 2 || messages[0].Role != "tool" || messages[1].Role != "tool" {
		t.Fatalf("tool messages = %+v, want two tool messages", messages)
	}
	if len(messages[0].Content) > toolResultMessageMaxChars+1024 {
		t.Fatalf("oversized tool message length = %d, want capped near %d", len(messages[0].Content), toolResultMessageMaxChars)
	}
	if !strings.Contains(messages[0].Content, "truncated to fit the model context") {
		t.Fatalf("oversized tool message = %q, want truncation note", messages[0].Content[:200])
	}
	if !strings.Contains(messages[1].Content, "green") {
		t.Fatalf("small tool message = %q, want full result", messages[1].Content)
	}
}

// TestToolResultMessagesStripDataURIFromError is the regression test for
// conv_ff1caffa123d39a9fd98f2ac: fal's 422 echoed the entire submitted audio as
// a base64 data URI inside the error body, which (a) dumped megabytes into the
// model's context and (b) let the final model over-read the raw "video_url:
// Field required" as a user instruction to "attach a video". The error fed to
// the model must have the inline media collapsed to a placeholder and be
// length-capped. The original error is still recorded verbatim on the harness
// step for debugging — this only governs model-facing evidence.
func TestToolResultMessagesStripDataURIFromError(t *testing.T) {
	// The shape of the actual fal 422 from the conversation: a required-field
	// error with the full submitted audio echoed in "input".
	rawError := `fal GET https://queue.fal.run/fal-ai/kling-video/requests/abc returned 422 Unprocessable Entity: {"detail":[{"type":"missing","loc":["body","video_url"],"msg":"Field required","input":{"audio_url":"data:audio/mpeg;base64,SUQzBAAAAAAAI1RTU0UAAAAPAAADTGF2ZjYwLjE2LjEwMQ"}}]}`
	failed := HarnessToolResult{
		Name:    "lip_sync",
		Status:  "failed",
		Summary: "lip sync failed",
		Error:   rawError,
	}

	messages := toolResultMessages([]HarnessToolResult{failed})
	if len(messages) != 1 {
		t.Fatalf("tool messages = %+v, want one", messages)
	}
	content := messages[0].Content
	if strings.Contains(content, "base64,SUQzB") {
		t.Fatalf("tool error leaked the inline media payload into model context: %q", truncateRunes(content, 200))
	}
	// json.Marshal HTML-escapes the angle brackets, so the placeholder surfaces
	// as the escaped form inside the JSON string.
	if !strings.Contains(content, "inline-media-omitted") {
		t.Fatalf("tool error = %q, want the data URI replaced with a placeholder", content)
	}
	// The diagnostic signal survives: the model can still report a 422 occurred.
	if !strings.Contains(content, "422") {
		t.Fatalf("tool error = %q, want the HTTP status preserved for an honest failure report", content)
	}
	if len(content) > toolErrorMaxChars+1024 {
		t.Fatalf("tool error length = %d, want capped near %d", len(content), toolErrorMaxChars)
	}
}

// TestHarnessThinkingNoteStripsDataURIFromToolError is the regression for the
// second leak path in conv_3232dd3836e50aa6402d8f51: the role:"tool" message
// path was already sanitized (TestToolResultMessagesStripDataURIFromError
// above), but formatHarnessPreparationThinking re-marshaled round.ToolResults
// verbatim into the "Tool results N" section of the model-facing thinking note
// — so the full base64 image survived into the primary model's context via the
// thinking block. The note must sanitize each result's error the same way the
// tool-message path does, while the raw error stays on run.Steps[].Tools for
// debugging telemetry.
func TestHarnessThinkingNoteStripsDataURIFromToolError(t *testing.T) {
	// The shape of the actual fal 422 from the conversation: a list-type error
	// on image_urls with the full submitted image echoed in "input".
	rawError := `fal GET https://queue.fal.run/fal-ai/kling-video/requests/abc returned 422 Unprocessable Entity: {"detail":[{"type":"list_type","loc":["body","image_urls"],"msg":"Input should be a valid list","input":"data:image/jpeg;base64,/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAA"}]}`
	preparation := HarnessPreparedTurn{
		Rounds: []HarnessToolRound{{
			Iteration: 1,
			ToolResults: []HarnessToolResult{{
				Name:    "generate_video",
				Status:  "failed",
				Summary: "generate_video failed",
				Error:   rawError,
			}},
		}},
	}
	note := formatHarnessPreparationThinking(preparation)
	// The base64 payload must not survive into the model-facing note.
	if strings.Contains(note, "base64,/9j/") || strings.Contains(note, "/9j/4AAQSkZJRg") {
		t.Fatalf("thinking note leaked the inline image payload into model context: %q", truncateRunes(note, 200))
	}
	// The data URI is collapsed to the same placeholder the tool-message path uses.
	if !strings.Contains(note, "inline-media-omitted") {
		t.Fatalf("thinking note = %q, want the data URI replaced with a placeholder", truncateRunes(note, 200))
	}
	// The diagnostic signal survives: the model can still report a 422 on image_urls.
	if !strings.Contains(note, "422") || !strings.Contains(note, "image_urls") {
		t.Fatalf("thinking note = %q, want 422 and image_urls preserved for an honest failure report", truncateRunes(note, 200))
	}
	// The raw error on the input fixture is untouched — telemetry keeps the verbatim
	// error for debugging (this is the contract from TestToolResultMessagesStripDataURIFromError).
	if preparation.Rounds[0].ToolResults[0].Error != rawError {
		t.Fatalf("sanitization must not mutate the source ToolResults (telemetry contract); the round's raw error was changed")
	}
}

// TestSanitizeToolErrorForModel covers the sanitizer directly: data URIs
// collapse, empty stays empty, and over-long errors truncate.
func TestSanitizeToolErrorForModel(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want func(string) bool
	}{
		{"empty", "", func(got string) bool { return got == "" }},
		{"data uri collapsed", "boom data:audio/mpeg;base64,AAAA end", func(got string) bool {
			return !strings.Contains(got, "AAAA") && strings.Contains(got, "<inline-media-omitted>")
		}},
		{"multiple data uris", "a:data:image/png;base64,ZZZ b:data:video/mp4;base64,YYY", func(got string) bool {
			return strings.Count(got, "<inline-media-omitted>") == 2 && !strings.Contains(got, "ZZZ") && !strings.Contains(got, "YYY")
		}},
		{"plain error preserved", "fal returned 504 Gateway Timeout", func(got string) bool {
			return got == "fal returned 504 Gateway Timeout"
		}},
		{"length capped", strings.Repeat("x", toolErrorMaxChars*4), func(got string) bool {
			// truncateRunes appends a "..." ellipsis beyond the cap, so allow a
			// few runes of slack.
			return len([]rune(got)) <= toolErrorMaxChars+len("...")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeToolErrorForModel(tc.in)
			if !tc.want(got) {
				t.Fatalf("sanitizeToolErrorForModel(%q) = %q", tc.in, got)
			}
		})
	}
}

func TestLoadFullSkillTruncatesOversizedBody(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	body := "---\nname: big\ndescription: Oversized skill.\n---\n\n" + strings.Repeat("instruction line\n", 4096)
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	loaded, err := loadFullSkill(SkillIndexEntry{Name: "big", Description: "Oversized skill.", Path: path})
	if err != nil {
		t.Fatalf("loadFullSkill returned error: %v", err)
	}
	if len(loaded.Body) > skillBodyReadLimit+256 {
		t.Fatalf("skill body length = %d, want capped near %d", len(loaded.Body), skillBodyReadLimit)
	}
	if !strings.Contains(loaded.Body, "[SKILL.md truncated") {
		t.Fatal("oversized skill body missing truncation marker")
	}
}

func TestParseHarnessToolPlanRejectsInvalidToolName(t *testing.T) {
	_, errors := parseHarnessToolPlan("```json\n{\"brief\":\"Do it.\",\"needsTools\":true,\"reason\":\"Need a tool.\",\"toolCalls\":[{\"name\":\"delete_all\",\"path\":\".\"}]}\n```")
	if !containsSubstring(errors, "name must be one of") {
		t.Fatalf("validation errors = %+v, want invalid tool name", errors)
	}
}

func TestParseHarnessToolPlanReportsPerElementDecodeErrors(t *testing.T) {
	tests := []struct {
		name      string
		plan      string
		wantError string
	}{
		{
			name:      "args as object",
			plan:      `{"brief":"Run it.","needsTools":true,"reason":"Need a command.","toolCalls":[{"name":"run_command","command":"ls","args":{"recursive":true}}]}`,
			wantError: "toolCalls[0].args must be an array of strings",
		},
		{
			name:      "params nested under args",
			plan:      `{"brief":"List files.","needsTools":true,"reason":"Need a listing.","toolCalls":[{"name":"list_files","args":{"path":""}}]}`,
			wantError: "tool parameters like path go directly on the call object, not nested under args",
		},
		{
			name:      "element not an object",
			plan:      `{"brief":"List files.","needsTools":true,"reason":"Need a listing.","toolCalls":["list_files"]}`,
			wantError: "toolCalls[0] must be a tool call object",
		},
		{
			name:      "toolCalls not an array",
			plan:      `{"brief":"List files.","needsTools":true,"reason":"Need a listing.","toolCalls":"list_files"}`,
			wantError: "toolCalls must be an array of tool call objects",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, errors := parseHarnessToolPlan(tt.plan)
			if !containsSubstring(errors, tt.wantError) {
				t.Fatalf("validation errors = %+v, want %q", errors, tt.wantError)
			}
		})
	}
}

func TestParseHarnessToolPlanRejectsMissingRequiredFields(t *testing.T) {
	_, errors := parseHarnessToolPlan("```json\n{\"brief\":\"Read it.\",\"needsTools\":true,\"reason\":\"Need file.\",\"toolCalls\":[{\"name\":\"read_file\"}]}\n```")
	if !containsSubstring(errors, "path is required") {
		t.Fatalf("validation errors = %+v, want missing path", errors)
	}
}

func TestParseHarnessToolPlanRejectsInconsistentToolDecision(t *testing.T) {
	_, errors := parseHarnessToolPlan("```json\n{\"brief\":\"No tools.\",\"needsTools\":false,\"reason\":\"No tools needed.\",\"toolCalls\":[{\"name\":\"list_files\",\"path\":\".\"}]}\n```")
	if !containsSubstring(errors, "toolCalls must be empty") {
		t.Fatalf("validation errors = %+v, want inconsistent needsTools error", errors)
	}
}

func TestFilesystemToolRegistryProjectsPromptAndValidationNames(t *testing.T) {
	registry := filesystemToolRegistry()
	catalog := registry.PromptCatalog()
	names := registry.NamesCSV()
	for _, definition := range registry.definitions {
		if !strings.Contains(catalog, definition.Name) {
			t.Fatalf("prompt catalog = %q, want tool name %q", catalog, definition.Name)
		}
		if !strings.Contains(catalog, definition.Example) {
			t.Fatalf("prompt catalog = %q, want example %q", catalog, definition.Example)
		}
		if !strings.Contains(names, definition.Name) {
			t.Fatalf("names = %q, want tool name %q", names, definition.Name)
		}
		if definition.Execute == nil {
			t.Fatalf("tool %q missing executor", definition.Name)
		}
		if definition.RequiresPermission() && definition.Permission == nil {
			t.Fatalf("tool %q requires permission but has no permission presenter", definition.Name)
		}
		if definition.Activity == nil {
			t.Fatalf("tool %q missing activity projector", definition.Name)
		}
	}
	_, errors := parseHarnessToolPlan("```json\n{\"brief\":\"Do it.\",\"needsTools\":true,\"reason\":\"Need a tool.\",\"toolCalls\":[{\"name\":\"delete_all\",\"path\":\".\"}]}\n```")
	if !containsSubstring(errors, "name must be one of "+names) {
		t.Fatalf("validation errors = %+v, want registry names %q", errors, names)
	}
}

func TestHarnessToolPlanValidationUsesSuppliedRegistry(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		{
			Name:        "skill_echo",
			Title:       "Skill echo",
			Description: "Test-only skill-backed tool.",
			Example:     `{"name":"skill_echo","content":"hello"}`,
			Risk:        HarnessToolRiskRead,
		},
	})
	plan, errors := parseHarnessToolPlanWithRegistry("```json\n{\"brief\":\"Use the skill.\",\"needsTools\":true,\"reason\":\"The active skill exposes this tool.\",\"toolCalls\":[{\"name\":\"skill_echo\",\"content\":\"hello\"}]}\n```", registry)
	if len(errors) > 0 {
		t.Fatalf("validation errors = %+v, want supplied registry to accept skill_echo", errors)
	}
	if len(plan.ToolCalls) != 1 || plan.ToolCalls[0].Name != "skill_echo" {
		t.Fatalf("plan = %+v, want skill_echo tool call", plan)
	}

	_, defaultErrors := parseHarnessToolPlan("```json\n{\"brief\":\"Use the skill.\",\"needsTools\":true,\"reason\":\"The default registry does not expose this tool.\",\"toolCalls\":[{\"name\":\"skill_echo\",\"content\":\"hello\"}]}\n```")
	if !containsSubstring(defaultErrors, "name must be one of") {
		t.Fatalf("default validation errors = %+v, want default registry rejection", defaultErrors)
	}
}

func TestRunCommandCatalogSupportsRequestedCommands(t *testing.T) {
	definition, ok := filesystemToolRegistry().Get("run_command")
	if !ok {
		t.Fatal("run_command missing from registry")
	}
	description := strings.ToLower(definition.Description)
	for _, want := range []string{"user", "skill", "provides a command"} {
		if !strings.Contains(description, want) {
			t.Fatalf("run_command description = %q, want %q", definition.Description, want)
		}
	}
	if !strings.Contains(definition.Example, `"command":"rg"`) {
		t.Fatalf("run_command example = %q, want search command example", definition.Example)
	}
}

func TestLoadSkillIndexReadsStandardSkillFrontmatter(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "cleanup")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: cleanup\ndescription: Use when the user asks to clean or refactor code.\n---\n\n# Cleanup\n\nFull body should not be needed for the index."), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	index, err := loadSkillIndex([]string{root})
	if err != nil {
		t.Fatalf("loadSkillIndex returned error: %v", err)
	}
	if len(index) != 1 {
		t.Fatalf("index = %+v, want one skill", index)
	}
	if index[0].Name != "cleanup" || index[0].Description != "Use when the user asks to clean or refactor code." || index[0].Path != skillPath {
		t.Fatalf("index entry = %+v, want parsed frontmatter", index[0])
	}
	loaded, err := loadFullSkill(index[0])
	if err != nil {
		t.Fatalf("loadFullSkill returned error: %v", err)
	}
	if !strings.Contains(loaded.Body, "Full body should not be needed for the index.") {
		t.Fatalf("loaded skill body = %q, want full SKILL.md", loaded.Body)
	}
}

func TestLoadSkillIndexFollowsSymlinkedSkillDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows")
	}
	root := t.TempDir()
	targetRoot := t.TempDir()
	targetSkill := filepath.Join(targetRoot, "memorybank")
	if err := os.MkdirAll(targetSkill, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	skillPath := filepath.Join(targetSkill, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: memorybank\ndescription: Store and retrieve notes.\n---\n\n# Memorybank\n"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := os.Symlink(targetSkill, filepath.Join(root, "memorybank")); err != nil {
		t.Fatalf("Symlink returned error: %v", err)
	}

	index, err := loadSkillIndex([]string{root})
	if err != nil {
		t.Fatalf("loadSkillIndex returned error: %v", err)
	}
	entry, ok := findSkillByName(index, "memorybank")
	if !ok {
		t.Fatalf("skill index = %+v, want symlinked memorybank skill", index)
	}
	if entry.Path != filepath.Join(root, "memorybank", "SKILL.md") {
		t.Fatalf("skill path = %q, want symlink path", entry.Path)
	}
}

func TestExplicitSkillSelectionMatchesDirectNameMention(t *testing.T) {
	index := []SkillIndexEntry{{Name: "memorybank", Description: "Store and retrieve notes.", Path: "/tmp/memorybank/SKILL.md"}}
	entry, reason, ok := explicitSkillSelection(index, "Post the above information to memorybank.")
	if !ok {
		t.Fatal("explicitSkillSelection did not match direct skill name mention")
	}
	if entry.Name != "memorybank" || !strings.Contains(reason, "mentioned") {
		t.Fatalf("selection = %+v reason %q, want direct memorybank selection", entry, reason)
	}
}

func containsSubstring(values []string, substring string) bool {
	for _, value := range values {
		if strings.Contains(value, substring) {
			return true
		}
	}
	return false
}

func TestOllamaClientChecksStatusAndListsModels(t *testing.T) {
	client := newOllamaClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/version":
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader(`{"version":"1.2.3"}`)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			case "/api/tags":
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body: io.NopCloser(strings.NewReader(`{"models":[{
						"name":"llava:7b",
						"modified_at":"2026-01-01T00:00:00Z",
						"size":123,
						"details":{"family":"llama","parameter_size":"7B"}
					},{
						"name":"x/flux2-klein:4b",
						"modified_at":"2026-01-02T00:00:00Z",
						"size":456,
						"details":{"family":"flux","parameter_size":"4B"}
					}]}`)),
					Header: http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			case "/api/show":
				data, _ := io.ReadAll(req.Body)
				if strings.Contains(string(data), "x/flux2-klein:4b") {
					return &http.Response{
						StatusCode: http.StatusOK,
						Status:     "200 OK",
						Body:       io.NopCloser(strings.NewReader(`{"capabilities":["completion","image-generation"],"model_info":{"architecture":"diffusion"}}`)),
						Header:     http.Header{"Content-Type": []string{"application/json"}},
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader(`{"capabilities":["completion","vision"],"model_info":{"gemma3.mm.tokens_per_image":256}}`)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Body:       io.NopCloser(strings.NewReader("not found")),
					Header:     http.Header{},
				}, nil
			}
		}),
	}, "http://ollama.test")

	status := client.Check(context.Background())
	if !status.Online || status.Version != "1.2.3" || status.BaseURL != "http://ollama.test" {
		t.Fatalf("status = %+v, want online 1.2.3 at test endpoint", status)
	}

	models, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels returned error: %v", err)
	}
	if len(models) != 2 || models[0].Name != "llava:7b" || models[0].Family != "llama" || models[0].Parameter != "7B" {
		t.Fatalf("models = %+v, want parsed ollama model details", models)
	}
	if models[0].ImageGeneration {
		t.Fatalf("vision model should not be marked as image generation: %+v", models[0])
	}
	if !models[1].ImageGeneration {
		t.Fatalf("image-generation model should be marked: %+v", models[1])
	}
}

func TestEnsureStorageDirs(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}
	for _, path := range []string{
		storage.Root,
		filepath.Join(storage.History, "conversations"),
		filepath.Join(storage.History, "indexes"),
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", path, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", path)
		}
	}
}

func TestChatConversationWithGeneratedImagesLifecycle(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	conversationID, _, _, _, err := writePendingChatConversation(config, ChatRequest{
		Model: "chat-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Paint a small house"},
		},
	})
	if err != nil {
		t.Fatalf("writePendingChatConversation returned error: %v", err)
	}

	err = appendChatAssistantTurnWithImages(
		config,
		conversationID,
		"Here is the generated image.",
		"",
		"chat-model",
		"ollama",
		"stop",
		[]string{"data:image/png;base64,iVBORw0KGgo="},
		"{}",
		fallbackHarnessRun("chat-model", "stop", 0),
		ImageGenerateRequest{Model: "image-model", Prompt: "Paint a small house", Width: 64, Height: 64, Steps: 2},
	)
	if err != nil {
		t.Fatalf("appendChatAssistantTurnWithImages returned error: %v", err)
	}

	conversations, err := listConversations(storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	if conversations[0].ID != conversationID {
		t.Fatalf("conversation id = %q, want %q", conversations[0].ID, conversationID)
	}
	if conversations[0].Kind != "chat" {
		t.Fatalf("conversation kind = %q, want chat", conversations[0].Kind)
	}

	if err := deleteConversation(storage, conversationID); err != nil {
		t.Fatalf("deleteConversation returned error: %v", err)
	}
	conversations, err = listConversations(storage)
	if err != nil {
		t.Fatalf("listConversations after delete returned error: %v", err)
	}
	if len(conversations) != 0 {
		t.Fatalf("conversation count after delete = %d, want 0", len(conversations))
	}
}

func TestChatImageAssistantTurnStoresToolMetadata(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	conversationID, _, _, _, err := writePendingChatConversation(config, ChatRequest{
		Model: "chat-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Paint early"},
		},
	})
	if err != nil {
		t.Fatalf("writePendingChatConversation returned error: %v", err)
	}
	conversations, err := listConversations(storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 || conversations[0].ID != conversationID {
		t.Fatalf("conversations = %+v, want pending chat conversation %s", conversations, conversationID)
	}
	detail, err := getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) != 1 || detail.Turns[0].Role != "user" {
		t.Fatalf("turns after pending write = %+v, want one user turn", detail.Turns)
	}

	err = appendChatAssistantTurnWithImages(
		config,
		conversationID,
		"Generated it.",
		"",
		"chat-model",
		"ollama",
		"stop",
		[]string{"data:image/png;base64,iVBORw0KGgo="},
		"{}",
		fallbackHarnessRun("chat-model", "stop", 0),
		ImageGenerateRequest{Model: "image-model", Prompt: "Paint early", Width: 64, Height: 64, Steps: 2},
	)
	if err != nil {
		t.Fatalf("appendChatAssistantTurnWithImages returned error: %v", err)
	}
	detail, err = getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation after result returned error: %v", err)
	}
	if len(detail.Turns) != 2 || detail.Turns[1].Role != "assistant" {
		t.Fatalf("turns after result = %+v, want user and assistant", detail.Turns)
	}
	if detail.Conversation.Stats.ArtifactCount != 1 {
		t.Fatalf("artifact count = %d, want 1", detail.Conversation.Stats.ArtifactCount)
	}
	tool, ok := detail.Turns[1].ProviderResponse["tool"].(map[string]any)
	if !ok || tool["name"] != "image_generation" || tool["model"] != "image-model" {
		t.Fatalf("assistant tool metadata = %+v, want image_generation via image-model", detail.Turns[1].ProviderResponse["tool"])
	}
}

func TestPurgeArchivedConversationsRemovesOnlySoftDeletedFolders(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	archivedID, _, _, _, err := writePendingChatConversation(config, ChatRequest{
		Model: "chat-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Archive me", Images: []string{"data:image/png;base64,iVBORw0KGgo="}},
		},
	})
	if err != nil {
		t.Fatalf("write archived conversation returned error: %v", err)
	}
	activeID, _, _, _, err := writePendingChatConversation(config, ChatRequest{
		Model: "chat-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Keep me", Images: []string{"data:image/png;base64,iVBORw0KGgo="}},
		},
	})
	if err != nil {
		t.Fatalf("write active conversation returned error: %v", err)
	}
	archivedPath, err := findConversationPath(storage, archivedID)
	if err != nil {
		t.Fatalf("find archived conversation returned error: %v", err)
	}
	activePath, err := findConversationPath(storage, activeID)
	if err != nil {
		t.Fatalf("find active conversation returned error: %v", err)
	}
	archivedDir := filepath.Dir(archivedPath)
	activeDir := filepath.Dir(activePath)

	if err := deleteConversation(storage, archivedID); err != nil {
		t.Fatalf("deleteConversation returned error: %v", err)
	}
	result, err := purgeArchivedConversations(storage)
	if err != nil {
		t.Fatalf("purgeArchivedConversations returned error: %v", err)
	}
	if result.DeletedConversations != 1 {
		t.Fatalf("deleted conversations = %d, want 1", result.DeletedConversations)
	}
	if result.DeletedAssets != 1 {
		t.Fatalf("deleted assets = %d, want 1", result.DeletedAssets)
	}
	if _, err := os.Stat(archivedDir); !os.IsNotExist(err) {
		t.Fatalf("archived dir still exists or stat failed differently: %v", err)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("active dir stat returned error: %v", err)
	}
}

func TestFindConversationPathResolvesCanonicalAndMismatchedLayouts(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	canonicalID, _, _, _, err := writePendingChatConversation(config, ChatRequest{
		Model:    "chat-model",
		Messages: []ChatMessage{{Role: "user", Content: "Canonical"}},
	})
	if err != nil {
		t.Fatalf("write canonical conversation returned error: %v", err)
	}
	canonicalPath, err := findConversationPath(storage, canonicalID)
	if err != nil {
		t.Fatalf("find canonical conversation returned error: %v", err)
	}
	if filepath.Base(filepath.Dir(canonicalPath)) != canonicalID {
		t.Fatalf("canonical path = %s, want a directory named %s", canonicalPath, canonicalID)
	}

	// A record whose directory name is not its ID (legacy tree shape) must
	// still resolve through the walk fallback.
	legacyDir := filepath.Join(storage.History, "conversations", "2025", "12", "legacy-folder")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy conversation returned error: %v", err)
	}
	legacy := HistoryConversation{
		ID:        "conv_legacy",
		CreatedAt: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
	}
	if err := writeJSONFile(filepath.Join(legacyDir, "conversation.json"), legacy); err != nil {
		t.Fatalf("write legacy conversation returned error: %v", err)
	}
	legacyPath, err := findConversationPath(storage, legacy.ID)
	if err != nil {
		t.Fatalf("find legacy conversation returned error: %v", err)
	}
	if legacyPath != filepath.Join(legacyDir, "conversation.json") {
		t.Fatalf("legacy path = %s, want %s", legacyPath, filepath.Join(legacyDir, "conversation.json"))
	}

	if _, err := findConversationPath(storage, "conv_missing"); err == nil {
		t.Fatal("findConversationPath on an unknown ID must fail")
	}
}

func TestChatConversationLifecycle(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	conversationID, err := writeChatConversation(
		config,
		ChatRequest{
			Model:  "chat-model",
			System: "Be useful.",
			Messages: []ChatMessage{
				{Role: "user", Content: "Explain markdown tables"},
			},
		},
		"Here is a table.",
		"",
		"chat-model",
		"ollama",
		"stop",
		12,
		"Markdown Tables",
		fallbackHarnessRun("chat-model", "stop", 12),
	)
	if err != nil {
		t.Fatalf("writeChatConversation returned error: %v", err)
	}

	conversations, err := listConversations(storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	if conversations[0].ID != conversationID {
		t.Fatalf("conversation id = %q, want %q", conversations[0].ID, conversationID)
	}
	if conversations[0].Kind != "chat" {
		t.Fatalf("conversation kind = %q, want chat", conversations[0].Kind)
	}
	if conversations[0].Title != "Markdown Tables" {
		t.Fatalf("conversation title = %q, want Markdown Tables", conversations[0].Title)
	}

	updated, err := updateConversationTitle(storage, conversationID, "Edited Title")
	if err != nil {
		t.Fatalf("updateConversationTitle returned error: %v", err)
	}
	if updated.Title != "Edited Title" {
		t.Fatalf("updated title = %q, want Edited Title", updated.Title)
	}

	detail, err := getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if detail.Conversation.ID != conversationID {
		t.Fatalf("detail conversation id = %q, want %q", detail.Conversation.ID, conversationID)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("detail turn count = %d, want 2", len(detail.Turns))
	}
	if detail.Turns[0].Role != "user" || detail.Turns[1].Role != "assistant" {
		t.Fatalf("turn roles = %q/%q, want user/assistant", detail.Turns[0].Role, detail.Turns[1].Role)
	}
	harnessRun, ok := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing harness run: %+v", detail.Turns[1].ProviderResponse)
	}
	if harnessRun["mode"] != "chat" || harnessRun["status"] != "completed" {
		t.Fatalf("harness run = %+v, want completed chat run", harnessRun)
	}
	loop, ok := harnessRun["loop"].(map[string]any)
	if !ok {
		t.Fatalf("harness run missing loop metadata: %+v", harnessRun)
	}
	if loop["maxSteps"] != float64(3) || loop["iterations"] != float64(1) || loop["stopReason"] != "final" {
		t.Fatalf("harness loop = %+v, want final single-iteration loop", loop)
	}
	steps, ok := harnessRun["steps"].([]any)
	if !ok || len(steps) != 1 {
		t.Fatalf("harness steps = %+v, want single honest saved step for a turn without live telemetry", harnessRun["steps"])
	}
	savedStep := harnessStepByKind(t, steps, "saved")
	if savedStep["status"] != "completed" || savedStep["tokens"] != float64(12) || savedStep["model"] != "chat-model" {
		t.Fatalf("saved step = %+v, want completed save metadata", savedStep)
	}
	if len(detail.Turns[0].Content) != 1 || detail.Turns[0].Content[0].Text != "Explain markdown tables" {
		t.Fatalf("initial user content = %+v, want text prompt", detail.Turns[0].Content)
	}

	appendedID, err := appendChatConversation(
		config,
		ChatRequest{
			ConversationID: conversationID,
			Model:          "chat-model",
			Messages: []ChatMessage{
				{Role: "user", Content: "Add one more example"},
			},
		},
		"Here is another example.",
		"",
		"chat-model",
		"ollama",
		"stop",
		8,
		fallbackHarnessRun("chat-model", "stop", 8),
	)
	if err != nil {
		t.Fatalf("appendChatConversation returned error: %v", err)
	}
	if appendedID != conversationID {
		t.Fatalf("appended id = %q, want %q", appendedID, conversationID)
	}
	detail, err = getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation after append returned error: %v", err)
	}
	if len(detail.Turns) != 4 {
		t.Fatalf("detail turn count after append = %d, want 4", len(detail.Turns))
	}
	if detail.Conversation.Stats.TurnCount != 4 {
		t.Fatalf("conversation turn count after append = %d, want 4", detail.Conversation.Stats.TurnCount)
	}
}

func TestHarnessRunChatStreamRecordsHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	var requestedModels []string
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     http.Header{},
			}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		requestedModel, _ := payload["model"].(string)
		requestedModels = append(requestedModels, requestedModel)
		options, _ := payload["options"].(map[string]any)
		if options == nil || options["num_ctx"] != float64(defaultOllamaNumCtx) {
			t.Fatalf("request options = %+v, want num_ctx %d on every call", payload["options"], defaultOllamaNumCtx)
		}
		if requestedModel == "harness-model" {
			if payload["stream"] == false {
				decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"General knowledge answer."}`
				triageBody := `{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader(triageBody)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			}
			t.Fatalf("harness model should not stream on the direct-answer path, got stream request for %q", requestedModel)
		}
		if payload["stream"] == false {
			t.Fatalf("unexpected non-stream request for model %q", requestedModel)
		}
		if requestedModel != "chat-box-model" {
			t.Fatalf("response stream model = %q, want chat-box-model", requestedModel)
		}
		// Assert the direct path leaves the system prompt untouched: the Ollama
		// client prepends req.System as messages[0] with role "system".
		const wantSystem = "You are Atelier, a precise local AI collaborator."
		msgs, _ := payload["messages"].([]any)
		if len(msgs) == 0 {
			t.Fatalf("streaming call messages is empty, want at least a system message")
		}
		firstMsg, _ := msgs[0].(map[string]any)
		if firstMsg["role"] != "system" || firstMsg["content"] != wantSystem {
			t.Fatalf("streaming call messages[0] = %+v, want role=system content=%q", firstMsg, wantSystem)
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Hello from selected chat model.","thinking":"Final model thought."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})
	app.runChatStream(context.Background(), "request-1", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		System:  "You are Atelier, a precise local AI collaborator.",
		Messages: []ChatMessage{
			{Role: "user", Content: "Say hello"},
		},
	})
	if strings.Join(requestedModels, ",") != "harness-model,chat-box-model" {
		t.Fatalf("provider request models = %v, want triage (harness model) then primary model stream", requestedModels)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if got := detail.Turns[1].Content[0].Text; got != "Hello from selected chat model." {
		t.Fatalf("assistant content = %q, want streamed content", got)
	}
	if got := detail.Turns[0].Request["model"]; got != "chat-box-model" {
		t.Fatalf("user turn request model = %q, want chat-box-model", got)
	}
	if got := detail.Turns[1].Model; got != "chat-box-model" {
		t.Fatalf("assistant turn model = %q, want chat-box-model", got)
	}
	if thinking := historyTextForTest(detail.Turns[1].Content, "thinking"); !strings.Contains(thinking, "Final model thought.") || strings.Contains(thinking, "Harness preparation") {
		t.Fatalf("assistant thinking = %q, want final model thinking and no harness prep", thinking)
	}
	harnessRun, ok := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing harness run: %+v", detail.Turns[1].ProviderResponse)
	}
	triage, ok := harnessRun["triage"].(map[string]any)
	if !ok || triage["needsTools"] != false {
		t.Fatalf("harness run triage = %+v, want needsTools false", harnessRun["triage"])
	}
	loop, ok := harnessRun["loop"].(map[string]any)
	if !ok {
		t.Fatalf("harness run missing loop metadata: %+v", harnessRun)
	}
	if loop["iterations"] != float64(0) {
		t.Fatalf("harness loop iterations = %v, want 0 on direct-answer path (tool planner never ran)", loop["iterations"])
	}
	steps, ok := harnessRun["steps"].([]any)
	if !ok || len(steps) != 6 {
		t.Fatalf("harness steps = %+v, want full lifecycle timeline", harnessRun["steps"])
	}
	triageStep := harnessStepByKind(t, steps, "triage")
	if triageStep["status"] != "completed" || triageStep["model"] != "harness-model" {
		t.Fatalf("triage step = %+v, want completed triage on harness model", triageStep)
	}
	streaming := harnessStepByKind(t, steps, "streaming")
	if streaming["status"] != "completed" || streaming["tokens"] != float64(3) {
		t.Fatalf("streaming step = %+v, want completed streaming metadata", streaming)
	}
}

// TestHarnessRunChatStreamRecordsCost covers the dollar ledger end to end for
// the chat path: OpenRouter's usage.cost on the final streamed chunk lands on
// the streaming step, sums into the run, and persists as the turn's
// providerResponse.costMicros. The harness (Ollama) contributes no cost, so
// the turn total is exactly the primary model's bill.
func TestHarnessRunChatStreamRecordsCost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("saveOpenRouterAPIKey returned error: %v", err)
	}

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "ollama.test":
			decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"General knowledge answer."}`
			triageBody := `{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(triageBody)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		case "openrouter.ai":
			if req.URL.Path == "/api/v1/models" {
				body := `{"data":[{"id":"anthropic/claude-3.5-sonnet","name":"Claude","context_length":200000,"architecture":{"input_modalities":["text"]},"supported_parameters":["tools"]}]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
					Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
			}
			body := strings.Join([]string{
				`data: {"model":"anthropic/claude-3.5-sonnet","choices":[{"delta":{"content":"Hello from OpenRouter."},"finish_reason":"stop"}]}`,
				`data: {"model":"anthropic/claude-3.5-sonnet","choices":[{"delta":{}}],"usage":{"prompt_tokens":25,"completion_tokens":3,"cost":0.000243}}`,
				`data: [DONE]`,
			}, "\n")
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		default:
			t.Fatalf("unexpected request host %q", req.URL.Host)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-1", ChatRequest{
		BaseURL:  "http://ollama.test",
		Model:    "anthropic/claude-3.5-sonnet",
		Provider: "openrouter",
		Messages: []ChatMessage{{Role: "user", Content: "Say hello"}},
	})

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}

	harnessRun, ok := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant turn missing harness run: %+v", detail.Turns[1].ProviderResponse)
	}
	steps, ok := harnessRun["steps"].([]any)
	if !ok {
		t.Fatalf("harness run missing steps: %+v", harnessRun)
	}
	streaming := harnessStepByKind(t, steps, "streaming")
	if got := streaming["costMicros"]; got != float64(243) {
		t.Fatalf("streaming step costMicros = %v, want 243", got)
	}
	// The turn total is JSON-persisted, so it reads back as float64.
	if got := detail.Turns[1].ProviderResponse["costMicros"]; got != float64(243) {
		t.Fatalf("turn costMicros = %v (%T), want 243", got, got)
	}
}

func TestHarnessRunChatStreamUsesOpenRouterWhenRequestSpecifiesIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("saveOpenRouterAPIKey returned error: %v", err)
	}

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "ollama.test":
			// Only the harness triage call should hit Ollama in this test.
			decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"General knowledge answer."}`
			triageBody := `{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(triageBody)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		case "openrouter.ai":
			// The capability lookup (ModelCapabilities) fetches /api/v1/models to
			// decide whether the response model accepts user-attached media. Return
			// a text-only model so the lookup resolves cleanly.
			if req.URL.Path == "/api/v1/models" {
				body := `{"data":[{"id":"anthropic/claude-3.5-sonnet","name":"Claude","context_length":200000,"architecture":{"input_modalities":["text","image"]},"supported_parameters":["tools"]}]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
					Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
			}
			if !strings.HasPrefix(req.URL.Path, "/api/v1/chat/completions") {
				t.Fatalf("unexpected OpenRouter path %q", req.URL.Path)
			}
			body := `data: {"model":"anthropic/claude-3.5-sonnet","choices":[{"delta":{"content":"Hello from OpenRouter."},"finish_reason":"stop"}]}` + "\n" +
				`data: [DONE]`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		default:
			t.Fatalf("unexpected request host %q", req.URL.Host)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-1", ChatRequest{
		BaseURL:  "http://ollama.test",
		Model:    "anthropic/claude-3.5-sonnet",
		Provider: "openrouter",
		Messages: []ChatMessage{{Role: "user", Content: "Say hello"}},
	})

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if got := detail.Turns[1].Content[0].Text; got != "Hello from OpenRouter." {
		t.Fatalf("assistant content = %q, want streamed OpenRouter content", got)
	}
	if got := detail.Turns[1].Provider; got != "openrouter" {
		t.Fatalf("assistant turn provider = %q, want openrouter", got)
	}
}

// TestRunChatStreamAllowsAudioOnOllamaForTranscription covers the softened
// audio-input policy: attached audio is a tool-consumable resource on any
// provider (the planner may run transcribe_audio via fal, or on OpenRouter send
// it as chat input). The previous hard reject — "audio input needs an
// OpenRouter model" — was removed so an Ollama primary model with a fal key can
// still transcribe. Here no fal key is configured, so the planner declines
// tools and the turn completes normally rather than failing: the audio is
// simply dropped at the Ollama adapter (it doesn't recognize the Audios field),
// matching how images-on-OpenRouter behaved before the vision fix. The user
// turn's audio attachment is still persisted so a later fal-keyed retry can
// re-read it.
func TestRunChatStreamAllowsAudioOnOllamaForTranscription(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })
	// No fal key configured: transcribe_audio is not registered, so the planner
	// can't pick it and the turn routes to the primary text model.

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				// Triage + planner both decline tools (no transcribe tool registered).
				decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"general knowledge"}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"I can't hear audio on this setup."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-audio-ollama", ChatRequest{
		BaseURL:  "http://ollama.test",
		Model:    "chat-box-model",
		Provider: "ollama",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "transcribe this clip",
			Audios:  []string{"data:audio/wav;base64,UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YQAAAAA="},
		}},
	})

	// The turn completed with both a user and an assistant turn — no hard reject.
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turns = %d, want 2 (user + assistant — the audio turn must not hard-fail)", len(detail.Turns))
	}
	// The user turn's audio attachment must be persisted as an artifact so a
	// later fal-keyed retry can re-read it.
	audioContent := false
	for _, c := range detail.Turns[0].Content {
		if c.Type == "audio" {
			audioContent = true
		}
	}
	if !audioContent {
		t.Fatalf("user turn did not persist an audio artifact: %+v", detail.Turns[0].Content)
	}
}

func TestTriageFailureStillRunsToolPlannerAndAnswers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	var requestedModels []string
	nonStreamCount := 0
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     http.Header{},
			}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		requestedModel, _ := payload["model"].(string)
		requestedModels = append(requestedModels, requestedModel)
		if payload["stream"] == false {
			nonStreamCount++
			if nonStreamCount == 1 {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader(`{"error":"triage model unavailable"}`)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			}
			plan := `{"brief":"Answer directly.","needsTools":false,"reason":"No tools needed.","toolCalls":[]}`
			body := `{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Answer despite triage failure."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	app.runChatStream(context.Background(), "request-triage-fail", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "What can you do?"},
		},
	})

	if strings.Join(requestedModels, ",") != "harness-model,harness-model,chat-box-model" {
		t.Fatalf("provider request models = %v, want triage (harness model), planner (harness model), then primary stream", requestedModels)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if got := detail.Turns[1].Content[0].Text; got != "Answer despite triage failure." {
		t.Fatalf("assistant content = %q, want streamed answer after fail-safe", got)
	}
	harnessRun, ok := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing harness run: %+v", detail.Turns[1].ProviderResponse)
	}
	triage, ok := harnessRun["triage"].(map[string]any)
	if !ok {
		t.Fatalf("harness run missing triage: %+v", harnessRun["triage"])
	}
	if errText, _ := triage["error"].(string); strings.TrimSpace(errText) == "" {
		t.Fatalf("triage error = %q, want recorded triage failure", errText)
	}
	if triage["needsTools"] != true {
		t.Fatalf("triage needsTools = %v, want fail-safe to the tool path", triage["needsTools"])
	}
	steps, ok := harnessRun["steps"].([]any)
	if !ok {
		t.Fatalf("harness run missing steps: %+v", harnessRun)
	}
	triageStep := harnessStepByKind(t, steps, "triage")
	if triageStep["status"] != "failed" {
		t.Fatalf("triage step status = %q, want failed when triage errored", triageStep["status"])
	}
}

func TestHarnessSelectsSkillLoadsBodyAndPersistsMetadata(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	skillDir := filepath.Join(home, ".atelier", "skills", "cleanup")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	skillBody := "---\nname: cleanup\ndescription: Use when the user asks to clean or refactor code.\n---\n\n# Cleanup\n\nSKILL BODY UNIQUE: preserve behavior and run tests first."
	if err := os.WriteFile(skillPath, []byte(skillBody), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	var prepSystem string
	var requestedModels []string
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     http.Header{},
			}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		requestedModel, _ := payload["model"].(string)
		requestedModels = append(requestedModels, requestedModel)
		if payload["stream"] == false {
			if requestedModel != "harness-model" {
				t.Fatalf("explicit skill turn should skip triage; got non-stream call for %q", requestedModel)
			}
			messages, _ := payload["messages"].([]any)
			lastMessage := messages[len(messages)-1].(map[string]any)
			content, _ := lastMessage["content"].(string)
			if strings.Contains(content, "Skill index:") {
				t.Fatal("explicit skill match should skip the LLM skill selector")
			}
			firstMessage := messages[0].(map[string]any)
			prepSystem, _ = firstMessage["content"].(string)
			body := "```json\n{\"brief\":\"Use the selected cleanup skill.\",\"needsTools\":false,\"reason\":\"Skill instructions are enough.\",\"toolCalls\":[]}\n```"
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":3}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Cleanup plan ready."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":4}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	app.runChatStream(context.Background(), "request-skill", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Please cleanup this code"},
		},
	})
	if strings.Join(requestedModels, ",") != "harness-model,chat-box-model" {
		t.Fatalf("provider request models = %v, want harness prep, final model", requestedModels)
	}
	if !strings.Contains(prepSystem, "SKILL BODY UNIQUE") {
		t.Fatalf("prep system = %q, want selected SKILL.md body", prepSystem)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	skill, ok := detail.Turns[1].ProviderResponse["skill"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing skill metadata: %+v", detail.Turns[1].ProviderResponse)
	}
	if skill["name"] != "cleanup" || skill["path"] != skillPath || skill["selected"] != true {
		t.Fatalf("skill metadata = %+v, want selected cleanup", skill)
	}
	harnessRun := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	runSkill := harnessRun["skill"].(map[string]any)
	if runSkill["name"] != "cleanup" {
		t.Fatalf("harness skill metadata = %+v, want cleanup", runSkill)
	}
	triage, ok := harnessRun["triage"].(map[string]any)
	if !ok || triage["needsTools"] != true || triage["responseMode"] != "text" || triage["reason"] != "user explicitly referenced a skill" {
		t.Fatalf("harness run triage = %+v, want explicit-skill reason with needsTools true and responseMode text", harnessRun["triage"])
	}
}

func TestHarnessExecutesSkillCommandInsteadOfDelegatingToFinalModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	commandLog := filepath.Join(home, "notesctl-args.txt")
	commandPath := filepath.Join(bin, "notesctl")
	commandScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + strconv.Quote(commandLog) + "\nprintf 'stored/path.md\\n'\n"
	if err := os.WriteFile(commandPath, []byte(commandScript), 0755); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	skillDir := filepath.Join(home, ".agents", "skills", "memorybank")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: memorybank\ndescription: Store notes using notesctl.\n---\n\nUse notesctl post --content TEXT --wait to store content."), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "workspace")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	var approvedCommands [][]string
	app.toolPermission = func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
		approvedCommands = append(approvedCommands, event.Command)
		return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
	}
	prepCalls := 0
	var responseSystem string
	var repairPrompt string
	var streamMessages []any
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		requestedModel, _ := payload["model"].(string)
		if payload["stream"] == false {
			if requestedModel != "harness-model" {
				t.Fatalf("explicit skill turn should skip triage; got non-stream call for %q", requestedModel)
			}
			prepCalls++
			if prepCalls == 1 {
				body := "The user wants to store the previous answer using the selected skill: notesctl post --content \"...\" --wait."
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			if prepCalls == 2 {
				messages := payload["messages"].([]any)
				lastMessage := messages[len(messages)-1].(map[string]any)
				repairPrompt, _ = lastMessage["content"].(string)
				body := `{"brief":"Report the stored note path from the tool output.","needsTools":true,"reason":"The selected skill requires running notesctl post.","toolCalls":[{"name":"run_command","command":"notesctl","args":["post","--content","Blue can indicate clear shallow water. Green often means algae. Brown often means suspended sediment.","--wait"]}]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			body := `{"brief":"Report that the selected skill stored the content using the tool output.","needsTools":false,"reason":"The command result is sufficient.","toolCalls":[]}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		streamMessages = payload["messages"].([]any)
		responseSystem, _ = streamMessages[0].(map[string]any)["content"].(string)
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Stored by the selected skill."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-memorybank", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "What does different sea color mean?"},
			{Role: "assistant", Content: "Blue can indicate clear shallow water. Green often means algae. Brown often means suspended sediment."},
			{Role: "user", Content: "Post the above information to memorybank."},
		},
	})

	commandArgs, err := os.ReadFile(commandLog)
	if err != nil {
		t.Fatalf("expected selected skill command to run: %v", err)
	}
	if !strings.Contains(string(commandArgs), "post\n--content\nBlue can indicate clear shallow water.") {
		t.Fatalf("command args = %q, want post with previous assistant content", string(commandArgs))
	}
	if len(approvedCommands) != 1 || approvedCommands[0][0] != "notesctl" {
		t.Fatalf("approved commands = %+v, want one notesctl permission request", approvedCommands)
	}
	if prepCalls != 3 {
		t.Fatalf("prepCalls = %d, want invalid plan, corrected plan, and closing round", prepCalls)
	}
	// The planner emitted prose, not JSON, so the correction is the format-
	// emphatic message demanding only the JSON object.
	if !strings.Contains(repairPrompt, "was not JSON") {
		t.Fatalf("repair prompt = %q, want the format-emphatic correction for a non-JSON response", repairPrompt)
	}
	if strings.Contains(responseSystem, "Tell the final model to run") {
		t.Fatalf("response system delegated tool call to final model: %q", responseSystem)
	}
	if strings.Contains(responseSystem, "stored/path.md") {
		t.Fatalf("response system embeds tool output: %q", responseSystem)
	}
	lastStreamMessage := streamMessages[len(streamMessages)-1].(map[string]any)
	if lastStreamMessage["role"] != "user" {
		t.Fatalf("last stream message = %+v, want user-role tool evidence message", lastStreamMessage)
	}
	if content, _ := lastStreamMessage["content"].(string); !strings.Contains(content, "stored/path.md") {
		t.Fatalf("tool observation = %q, want command output", content)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	harnessRun := detail.Turns[len(detail.Turns)-1].ProviderResponse["harnessRun"].(map[string]any)
	triage, ok := harnessRun["triage"].(map[string]any)
	if !ok || triage["needsTools"] != true || triage["reason"] != "user explicitly referenced a skill" {
		t.Fatalf("harness run triage = %+v, want explicit-skill reason with needsTools true", harnessRun["triage"])
	}
}

func TestHarnessModelPlansKnowledgedPost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	commandLog := filepath.Join(home, "kc-args.txt")
	commandPath := filepath.Join(bin, "kc")
	commandScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + strconv.Quote(commandLog) + "\nprintf 'job id: 12345\\n'\n"
	if err := os.WriteFile(commandPath, []byte(commandScript), 0755); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	skillDir := filepath.Join(home, ".agents", "skills", "knowledged")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: knowledged\ndescription: Store knowledge using kc.\n---\n\nUse kc post --title TITLE --content CONTENT to store knowledge."), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "workspace")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	app.toolPermission = func(context.Context, ToolPermissionRequestEvent) ToolPermissionDecision {
		return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
	}
	prepCalls := 0
	var prepSystem string
	var nonStreamPrompts []string
	var nonStreamRoles []string
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		requestedModel, _ := payload["model"].(string)
		if payload["stream"] == false {
			if requestedModel != "harness-model" {
				t.Fatalf("explicit skill turn should skip triage; got non-stream call for %q", requestedModel)
			}
			prepCalls++
			messages := payload["messages"].([]any)
			lastMessage := messages[len(messages)-1].(map[string]any)
			content, _ := lastMessage["content"].(string)
			nonStreamPrompts = append(nonStreamPrompts, content)
			role, _ := lastMessage["role"].(string)
			nonStreamRoles = append(nonStreamRoles, role)
			if prepCalls == 1 {
				firstMessage := messages[0].(map[string]any)
				prepSystem, _ = firstMessage["content"].(string)
				if !strings.Contains(prepSystem, "Use kc post") {
					t.Fatalf("prep system = %q, want active knowledged skill instructions", prepSystem)
				}
				body := "```json\n{\"brief\":\"Post the previous assistant response to knowledged with kc and report the result.\",\"needsTools\":true,\"reason\":\"The selected knowledged skill says to use kc post, and the user asked to post the previous answer.\",\"toolCalls\":[{\"name\":\"run_command\",\"command\":\"kc\",\"args\":[\"post\",\"--title\",\"Sapiens: A Brief History of Humankind\",\"--content\",\"Sapiens: A Brief History of Humankind\\nYuval Noah Harari argues that shared myths let humans cooperate at scale.\"]}]}\n```"
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			body := "```json\n{\"brief\":\"Report that knowledged stored the content from the kc output.\",\"needsTools\":false,\"reason\":\"The command result is sufficient.\",\"toolCalls\":[]}\n```"
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Stored in knowledged."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-knowledged", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Give me a note about Sapiens."},
			{Role: "assistant", Content: "Sapiens: A Brief History of Humankind\nYuval Noah Harari argues that shared myths let humans cooperate at scale."},
			{Role: "user", Content: "Post this to knowledged."},
		},
	})

	commandArgs, err := os.ReadFile(commandLog)
	if err != nil {
		t.Fatalf("expected knowledged command to run: %v", err)
	}
	args := string(commandArgs)
	if !strings.Contains(args, "post\n--title\nSapiens: A Brief History of Humankind\n--content\nSapiens: A Brief History of Humankind") {
		t.Fatalf("command args = %q, want kc post with derived title and previous assistant content", args)
	}
	if prepCalls != 2 {
		t.Fatalf("prepCalls = %d, want planning round with tools then closing round", prepCalls)
	}
	if len(nonStreamRoles) != 2 || nonStreamRoles[1] != "tool" {
		t.Fatalf("non-stream roles = %+v, want tool result message in second planning round", nonStreamRoles)
	}
	if !strings.Contains(nonStreamPrompts[1], "job id: 12345") {
		t.Fatalf("second planning prompt = %q, want kc command output as tool observation", nonStreamPrompts[1])
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	harnessRun := detail.Turns[len(detail.Turns)-1].ProviderResponse["harnessRun"].(map[string]any)
	triage, ok := harnessRun["triage"].(map[string]any)
	if !ok || triage["needsTools"] != true || triage["reason"] != "user explicitly referenced a skill" {
		t.Fatalf("harness run triage = %+v, want explicit-skill reason with needsTools true", harnessRun["triage"])
	}
}

func TestHarnessExecutesFilesystemToolBeforeSelectedModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(config.Tools.Filesystem.Root, "status.txt"), []byte("Project status: green"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	var responseSystem string
	var plannerSystem string
	var streamMessages []any
	prepCalls := 0
	nonStreamCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     http.Header{},
			}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			nonStreamCount++
			if nonStreamCount == 1 {
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"Read status.txt to answer the status question.","reason":"The status lives in the workspace."}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			}
			prepCalls++
			if messages, ok := payload["messages"].([]any); ok && len(messages) > 0 {
				if firstMessage, ok := messages[0].(map[string]any); ok {
					if system, _ := firstMessage["content"].(string); system != "" {
						plannerSystem = system
					}
				}
			}
			body := "{\"model\":\"harness-model\",\"message\":{\"role\":\"assistant\",\"content\":\"```json\\n{\\\"brief\\\":\\\"Use the status file to answer.\\\",\\\"needsTools\\\":true,\\\"reason\\\":\\\"The user asks for project status from the workspace.\\\",\\\"toolCalls\\\":[{\\\"name\\\":\\\"read_file\\\",\\\"path\\\":\\\"status.txt\\\"}]}\\n```\"},\"done\":true,\"done_reason\":\"stop\",\"eval_count\":2}"
			if prepCalls > 1 {
				body = "{\"model\":\"harness-model\",\"message\":{\"role\":\"assistant\",\"content\":\"```json\\n{\\\"brief\\\":\\\"Answer that the project status is green based on the status file.\\\",\\\"needsTools\\\":false,\\\"reason\\\":\\\"The status file provided enough context.\\\",\\\"toolCalls\\\":[]}\\n```\"},\"done\":true,\"done_reason\":\"stop\",\"eval_count\":2}"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}
		messages, ok := payload["messages"].([]any)
		if !ok || len(messages) == 0 {
			t.Fatalf("stream request messages = %+v, want handoff", payload["messages"])
		}
		// A system message is optional: with no user-facing system prompt and
		// the per-turn note now in the message stream, the request may begin
		// directly with the user turn. Capture it only if present.
		if firstMsg, ok := messages[0].(map[string]any); ok && firstMsg["role"] == "system" {
			responseSystem, _ = firstMsg["content"].(string)
		}
		streamMessages = messages
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"The project is green."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	app.runChatStream(context.Background(), "request-tools", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "What is the project status?"},
		},
	})
	// The tool-evidence note rides in the message stream (prepended to the
	// evidence user message), not the system prompt.
	lastStreamMsg, _ := streamMessages[len(streamMessages)-1].(map[string]any)
	lastStreamContent, _ := lastStreamMsg["content"].(string)
	if !strings.Contains(lastStreamContent, "observations appear at the end of the conversation") {
		t.Fatalf("last stream message = %q, want tool evidence note", lastStreamContent)
	}
	if strings.Contains(responseSystem, "Use the status file to answer") {
		t.Fatalf("response system contains planner brief: %q", responseSystem)
	}
	if strings.Contains(responseSystem, "Project status: green") {
		t.Fatalf("response system embeds tool output: %q", responseSystem)
	}
	lastStreamMessage := streamMessages[len(streamMessages)-1].(map[string]any)
	if lastStreamMessage["role"] != "user" {
		t.Fatalf("last stream message = %+v, want user-role tool evidence message", lastStreamMessage)
	}
	if content, _ := lastStreamMessage["content"].(string); !strings.Contains(content, "Project status: green") {
		t.Fatalf("tool observation = %q, want status file content", content)
	}
	if !strings.Contains(lastStreamMessage["content"].(string), "[Tool observations]") {
		t.Fatalf("tool observation message = %q, want [Tool observations] header", lastStreamMessage["content"])
	}
	if prepCalls != 2 {
		t.Fatalf("harness prep calls = %d, want planning round with tools then closing round", prepCalls)
	}
	if !strings.Contains(plannerSystem, "Read status.txt to answer the status question.") {
		t.Fatalf("planner system = %q, want triage tool task seeded", plannerSystem)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if got := detail.Turns[1].Content[0].Text; got != "The project is green." {
		t.Fatalf("assistant content = %q, want final model answer", got)
	}
	if thinking := historyTextForTest(detail.Turns[1].Content, "thinking"); !strings.Contains(thinking, "Tool results") || !strings.Contains(thinking, "Project status: green") {
		t.Fatalf("assistant thinking = %q, want tool results", thinking)
	}
	harnessRun, ok := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing harness run: %+v", detail.Turns[1].ProviderResponse)
	}
	steps, ok := harnessRun["steps"].([]any)
	if !ok {
		t.Fatalf("harness steps = %+v, want timeline", harnessRun["steps"])
	}
	toolStep := harnessStepByKind(t, steps, "tool_call")
	if toolStep["status"] != "completed" || toolStep["provider"] != "tools" {
		t.Fatalf("tool step = %+v, want completed tool call", toolStep)
	}
	activities, ok := toolStep["tools"].([]any)
	if !ok || len(activities) != 1 {
		t.Fatalf("tool activities = %+v, want one activity", toolStep["tools"])
	}
	activity, ok := activities[0].(map[string]any)
	if !ok || activity["name"] != "read_file" || activity["status"] != "completed" {
		t.Fatalf("tool activity = %+v, want completed read_file", activities[0])
	}
	if path, _ := activity["path"].(string); !strings.HasSuffix(path, "status.txt") {
		t.Fatalf("tool activity path = %q, want status.txt", path)
	}
	// The planner's emitted call params are recorded on the activity so they're
	// inspectable post-hoc — the result only carries what the tool produced.
	call, ok := activity["call"].(map[string]any)
	if !ok {
		t.Fatalf("tool activity call = %+v, want the recorded plan call", activity["call"])
	}
	if call["name"] != "read_file" {
		t.Fatalf("tool activity call.name = %q, want read_file", call["name"])
	}
	if callPath, _ := call["path"].(string); !strings.HasSuffix(callPath, "status.txt") {
		t.Fatalf("tool activity call.path = %q, want status.txt", callPath)
	}
}

// TestHarnessPlannerSeesAttachmentNote is the regression test for
// conv_dc0c0433ceb1b84826cec959: triage routed a "lip sync the audio to the
// video" turn to lip_sync (it saw the attachments via messagesWithAttachmentNotes),
// but the planner received the bare user text with no attachment note and so
// concluded the required audio+video "weren't provided" — making no tool call.
// The fix annotates the planner's latest user message with the same note. This
// test asserts the note reaches the planner request, not the lip_sync outcome
// itself (that would require mocking fal.ai); the attachment visibility is the
// exact gap that caused the missed call.
func TestHarnessPlannerSeesAttachmentNote(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	// Minimal container magic bytes so StartChatTurn's isAudioBytes/isVideoBytes
	// validation accepts the attachments and persists the turn. A WAV header for
	// audio and an MP4 "ftyp" box for video — exactly what those sniffers look for.
	wav := base64.StdEncoding.EncodeToString(append([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x00\x00\x00\x00"), 0x00))
	mp4 := base64.StdEncoding.EncodeToString([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42\x00\x00\x00\x00"))
	attachedAudio := "data:audio/wav;base64," + wav
	attachedVideo := "data:video/mp4;base64," + mp4

	app := NewApp()
	var plannerUserContent string
	nonStreamCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Body:       io.NopCloser(strings.NewReader("not found")),
				Header:     http.Header{},
			}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			nonStreamCount++
			if nonStreamCount == 1 {
				// Triage: route to a tool task, mirroring the lip_sync decision.
				decision := `{"needsTools":true,"responseMode":"video","toolTask":"lip_sync the attached audio to the attached video","reason":"The user wants to lip-sync an attached audio clip to a video."}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
				}, nil
			}
			// Planning round 1: capture the latest user message the planner saw.
			// The point is to inspect what the planner received, not to drive a
			// real lip_sync. The plan declines tools, so for a video-mode turn the
			// loop now feeds that back as a correction (a media turn routed to
			// tools must not be declined outright) and retries — capture only on
			// the first planning call so the assertion targets the attachment note,
			// not the subsequent correction message.
			if nonStreamCount == 2 {
				if messages, ok := payload["messages"].([]any); ok {
					for i := len(messages) - 1; i >= 0; i-- {
						m, ok := messages[i].(map[string]any)
						if !ok || m["role"] != "user" {
							continue
						}
						if content, _ := m["content"].(string); content != "" {
							plannerUserContent = content
						}
						break
					}
				}
			}
			plan := `{"brief":"Proceed with lip_sync using the attached audio and video.","needsTools":false,"reason":"Attachments are present; final model can confirm.","toolCalls":[]}`
			body := `{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"ok"},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	app.runChatStream(context.Background(), "request-attachments", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Lipsync the audio to the video.", Audios: []string{attachedAudio}, Videos: []string{attachedVideo}},
		},
	})

	if plannerUserContent == "" {
		t.Fatalf("planner never received a user message; nonStreamCount=%d", nonStreamCount)
	}
	if !strings.HasPrefix(plannerUserContent, "[Attachments: 1 audio clip, 1 video]") {
		t.Fatalf("planner user content = %q, want it to start with the attachment note", plannerUserContent)
	}
	if !strings.Contains(plannerUserContent, "Lipsync the audio to the video.") {
		t.Fatalf("planner user content = %q, original text must survive after the note", plannerUserContent)
	}
}

func TestHarnessFeedsToolFailureBackToPlanner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	streamCalls := 0
	nonStreamCount := 0
	var failureObservationPrompt string
	var failureObservationRole string
	var streamMessages []any
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			nonStreamCount++
			if nonStreamCount == 1 {
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"Read missing-status.txt and report its contents.","reason":"The answer depends on a workspace file."}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			prepCalls++
			if prepCalls == 1 {
				body := `{"brief":"Read the missing status file before answering.","needsTools":true,"reason":"The answer depends on the actual file content.","toolCalls":[{"name":"read_file","path":"missing-status.txt"}]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			messages := payload["messages"].([]any)
			lastMessage := messages[len(messages)-1].(map[string]any)
			failureObservationPrompt, _ = lastMessage["content"].(string)
			failureObservationRole, _ = lastMessage["role"].(string)
			body := `{"brief":"The status file could not be read. Tell the user plainly that the read failed and why; do not claim success.","needsTools":false,"reason":"The failed read is the answer-relevant evidence.","toolCalls":[]}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		streamCalls++
		streamMessages = payload["messages"].([]any)
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"I couldn't read the missing status file."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-missing-tool", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Read the missing status file and tell me what it says."},
		},
	})

	if prepCalls != 2 {
		t.Fatalf("prepCalls = %d, want failure fed back for a second planning round", prepCalls)
	}
	if streamCalls != 1 {
		t.Fatalf("streamCalls = %d, want final model called with failure observation", streamCalls)
	}
	if failureObservationRole != "tool" || !strings.Contains(failureObservationPrompt, `"status":"failed"`) {
		t.Fatalf("planner follow-up message role=%q content=%q, want failed tool observation", failureObservationRole, failureObservationPrompt)
	}
	lastStreamMessage := streamMessages[len(streamMessages)-1].(map[string]any)
	if lastStreamMessage["role"] != "user" {
		t.Fatalf("last stream message = %+v, want user-role tool evidence message", lastStreamMessage)
	}
	if content, _ := lastStreamMessage["content"].(string); !strings.Contains(content, `"status":"failed"`) {
		t.Fatalf("final model observation = %q, want failed tool result", content)
	}
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	assistant := detail.Turns[1]
	if text := assistant.Content[0].Text; text != "I couldn't read the missing status file." {
		t.Fatalf("assistant text = %q, want final model failure report", text)
	}
	harnessRun := assistant.ProviderResponse["harnessRun"].(map[string]any)
	if harnessRun["status"] != "completed" {
		t.Fatalf("harness status = %q, want completed run that reported the failure", harnessRun["status"])
	}
	toolStep := harnessStepByKind(t, harnessRun["steps"].([]any), "tool_call")
	activities := toolStep["tools"].([]any)
	activity := activities[0].(map[string]any)
	if activity["name"] != "read_file" || activity["status"] != "failed" {
		t.Fatalf("tool activity = %+v, want failed read_file", activity)
	}
}

// TestHarnessReplanRoundKeepsUserRequest drives the shape one recorded turn
// ended on: a tool fails, and the replan round's history budget — the num_ctx
// floor, beside a planner prompt that fills the window — cannot hold the plan
// echo and the tool result together. The request used to be the message that
// fell off, so the planner replanned against a result it could no longer see
// the question for. It must ride into every replan round.
func TestHarnessReplanRoundKeepsUserRequest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	// Small enough that the planner's history budget sits on its floor: the
	// tool catalog alone overflows this window.
	config.Providers.Ollama.NumCtx = 2048
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	const request = "Read the missing status file and tell me what it says."
	completion := func(content string) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(content) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}
	}
	var plannerRounds [][]any // each planning request's messages, in order
	triaged := false
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			// The planner's is the only request whose schema has toolCalls.
			schema, _ := payload["format"].(map[string]any)
			properties, _ := schema["properties"].(map[string]any)
			if _, isPlanner := properties["toolCalls"]; !isPlanner {
				if triaged {
					return completion(`{"selected":false,"name":"","description":"","reason":"","path":""}`), nil
				}
				triaged = true
				return completion(`{"needsTools":true,"responseMode":"text","toolTask":"Read missing-status.txt and report its contents.","reason":"The answer depends on a workspace file."}`), nil
			}
			plannerRounds = append(plannerRounds, payload["messages"].([]any))
			if len(plannerRounds) == 1 {
				// A strict-mode-sized plan echo: past the whole floor budget.
				return completion(`{"brief":"` + strings.Repeat("p", 2400) + `","needsTools":true,"reason":"The answer depends on the actual file content.","toolCalls":[{"name":"read_file","path":"missing-status.txt"}]}`), nil
			}
			return completion(`{"brief":"The status file could not be read.","needsTools":false,"reason":"The failed read is the answer-relevant evidence.","toolCalls":[]}`), nil
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"I couldn't read the missing status file."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-replan", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Earlier question"},
			{Role: "assistant", Content: "Earlier answer"},
			{Role: "user", Content: request},
		},
	})

	if len(plannerRounds) != 2 {
		t.Fatalf("planning rounds = %d, want the failure fed back for a second round", len(plannerRounds))
	}
	message := func(round int, index int) (string, string) {
		t.Helper()
		messages := plannerRounds[round]
		// The Ollama adapter carries the system prompt as a leading message.
		if first, _ := messages[0].(map[string]any); first["role"] == "system" {
			messages = messages[1:]
		}
		if index < 0 {
			index += len(messages)
		}
		entry, _ := messages[index].(map[string]any)
		role, _ := entry["role"].(string)
		content, _ := entry["content"].(string)
		return role, content
	}
	if role, content := message(0, -1); role != "user" || content != request {
		t.Fatalf("round 1 ends with {%s %q}, want the request", role, content)
	}

	// Round 2 is the replan: the request, the plan echo, and the failed
	// observation — the request marked as the start of what survived, the two
	// earlier turns dropped.
	// (One more than three counts the leading system message.)
	if got := len(plannerRounds[1]); got != 3 && got != 4 {
		t.Fatalf("round 2 carried %d messages, want the request, the plan echo, and the tool result (the request was cut: %+v)", got, plannerRounds[1])
	}
	role, content := message(1, 0)
	if role != "user" || !strings.HasPrefix(content, contextOmittedMarker+"\n\n"+request) {
		t.Fatalf("round 2 opens with {%s %q}, want the request behind the omission marker", role, content)
	}
	if role, _ := message(1, 1); role != "assistant" {
		t.Fatalf("round 2 message 1 is %q, want the echoed plan keeping the role order", role)
	}
	if role, content := message(1, 2); role != "tool" || !strings.Contains(content, `"status":"failed"`) {
		t.Fatalf("round 2 ends with {%s %q}, want the failed tool observation", role, content)
	}

	// The ledger says the same: nothing dropped in round 1, the two earlier
	// turns in round 2, against the window the budget used.
	run := persistedHarnessRun(t, config, 1)
	var planning []map[string]any
	for _, step := range run["steps"].([]any) {
		if entry, _ := step.(map[string]any); entry["kind"] == "planning" {
			planning = append(planning, entry)
		}
	}
	if len(planning) != 2 {
		t.Fatalf("planning steps = %d, want 2", len(planning))
	}
	for round, wantTruncated := range []float64{0, 2} {
		snapshot, _ := planning[round]["request"].(map[string]any)
		if snapshot["truncatedMessages"] != wantTruncated && !(round == 0 && snapshot["truncatedMessages"] == nil) {
			t.Fatalf("planning round %d truncatedMessages = %v, want %v", round+1, snapshot["truncatedMessages"], wantTruncated)
		}
		if snapshot["numCtx"] != float64(2048) {
			t.Fatalf("planning round %d numCtx = %v, want the configured window the budget used", round+1, snapshot["numCtx"])
		}
	}
}

func TestHarnessCautionsFinalModelAfterRepeatedInvalidPlans(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skillDir := filepath.Join(home, ".agents", "skills", "knowledged")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: knowledged\ndescription: Store knowledge using kc.\n---\n\nUse kc post --title TITLE --content CONTENT to store knowledge."), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	streamCalls := 0
	var responseMessages []map[string]any
	var retryPrompt string
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			prepCalls++
			if prepCalls > 1 {
				messages := payload["messages"].([]any)
				lastMessage := messages[len(messages)-1].(map[string]any)
				retryPrompt, _ = lastMessage["content"].(string)
			}
			body := "I should use the knowledged command to post this, but I cannot fit the full JSON plan before the output limit."
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"length","eval_count":1024}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		streamCalls++
		rawMessages := payload["messages"].([]any)
		responseMessages = make([]map[string]any, len(rawMessages))
		for i, m := range rawMessages {
			responseMessages[i] = m.(map[string]any)
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"I couldn't post this to knowledged because the harness could not prepare the command."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-invalid-skill-plan", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Tell me the story behind Nataraja."},
			{Role: "assistant", Content: "Nataraja represents Shiva's cosmic dance of creation, preservation, and dissolution."},
			{Role: "user", Content: "Post this to knowledged."},
		},
	})

	if prepCalls != harnessChatMaxSteps {
		t.Fatalf("prepCalls = %d, want validation feedback retries up to the step cap", prepCalls)
	}
	if streamCalls != 1 {
		t.Fatalf("streamCalls = %d, want final model called once with the invalid-plan note", streamCalls)
	}
	// The invalid-plan note rides in the message stream (a trailing user
	// message), NOT in the system prompt — mutating message #0 per-turn would
	// invalidate the prefix cache.
	lastMsg := responseMessages[len(responseMessages)-1]
	if lastMsg["role"] != "user" {
		t.Fatalf("last message role = %v, want 'user' (note carrier)", lastMsg["role"])
	}
	lastContent, _ := lastMsg["content"].(string)
	if lastContent != invalidPlanSystemNote {
		t.Fatalf("last message = %q, want only the invalid-plan note (no planner brief)", lastContent)
	}
	if !strings.Contains(retryPrompt, "hit the output token limit") {
		t.Fatalf("retry prompt = %q, want truncated-plan feedback", retryPrompt)
	}
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	assistant := detail.Turns[1]
	if text := assistant.Content[0].Text; !strings.Contains(text, "couldn't post this to knowledged") {
		t.Fatalf("assistant text = %q, want honest failure report from final model", text)
	}
	harnessRun := assistant.ProviderResponse["harnessRun"].(map[string]any)
	if harnessRun["status"] != "completed" {
		t.Fatalf("harness status = %q, want completed run with the invalid-plan note", harnessRun["status"])
	}
	loop := harnessRun["loop"].(map[string]any)
	if loop["iterations"] != float64(harnessChatMaxSteps) {
		t.Fatalf("loop = %+v, want iterations at the step cap", loop)
	}
}

// TestGenerationPlanningExhaustedReplacesFinalModel reproduces
// conv_930b7b065de90e53087acd24: an image-mode turn where the planner emitted
// malformed (non-JSON) tool-call syntax for every planning round, exhausting
// the loop without ever running a tool. Previously the harness fell through to
// the final chat model, which hallucinated a dalle.text2im JSON stub. Now the
// harness bypasses the final model and emits a deterministic notice instead.
func TestGenerationPlanningExhaustedReplacesFinalModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	streamCalls := 0
	imageCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/generate":
			imageCalls++
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"image-model","image":"iVBORw0KGgo=","done":true}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				prepCalls++
				if prepCalls == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate the requested image.","reason":"The user asked to create an image."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				// Every planning round emits pseudo-syntax with NO recoverable tool
				// call — no name(...), name{...}, or <invoke name=…> that dialect
				// recovery (planner_dialect_recovery_test.go) could salvage — so the
				// turn genuinely exhausts. A recoverable dialect would instead
				// execute the call; this test guards the truly-unrecoverable path,
				// mirroring the final-model hallucination in
				// conv_930b7b065de90e53087acd24.
				body := `<|tool_call|>Action: render the sunset image now<|tool_call|>`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":10}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			streamCalls++
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"{\"action\":\"dalle.text2im\"}"},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-image-planning-exhausted", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create an image of a sunset."},
		},
	})

	if want := harnessChatMaxSteps + 1; prepCalls != want {
		t.Fatalf("prepCalls = %d, want %d (triage + %d malformed planning rounds)", prepCalls, want, harnessChatMaxSteps)
	}
	if streamCalls != 0 {
		t.Fatalf("streamCalls = %d, want 0: the final chat model must be bypassed when a generation turn exhausts planning with no tool output", streamCalls)
	}
	if imageCalls != 0 {
		t.Fatalf("imageCalls = %d, want 0: no generate_image tool should run when the plan never validates", imageCalls)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	assistant := detail.Turns[1]
	text := assistant.Content[0].Text
	if !strings.Contains(text, "no image was generated") {
		t.Fatalf("assistant text = %q, want the deterministic generation-planning-exhausted notice", text)
	}
	if strings.Contains(text, "dalle.text2im") {
		t.Fatalf("assistant text = %q, must not contain hallucinated model output", text)
	}
	// No media artifact should be persisted.
	if len(historyImagesForTest(assistant.Content)) != 0 {
		t.Fatalf("assistant content = %+v, want no image artifact", assistant.Content)
	}
	harnessRun := assistant.ProviderResponse["harnessRun"].(map[string]any)
	if harnessRun["status"] != "completed" {
		t.Fatalf("harness status = %q, want completed", harnessRun["status"])
	}
	if got := assistant.ProviderResponse["doneReason"]; got != "generation_planning_exhausted" {
		t.Fatalf("assistant doneReason = %v, want generation_planning_exhausted", got)
	}
}

func TestBlankFinalModelProducesHarnessNotice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(config.Tools.Filesystem.Root, "status.txt"), []byte("Queued as job-123"), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	nonStreamCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			nonStreamCount++
			if nonStreamCount == 1 {
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"Read status.txt and confirm the status.","reason":"Need the actual status file."}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			prepCalls++
			if prepCalls == 1 {
				body := "```json\n{\"brief\":\"Read status, then confirm the result.\",\"needsTools\":true,\"reason\":\"Need the actual status file.\",\"toolCalls\":[{\"name\":\"read_file\",\"path\":\"status.txt\"}]}\n```"
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			body := "```json\n{\"brief\":\"Status file was read successfully; confirm completion.\",\"needsTools\":false,\"reason\":\"Existing result is sufficient.\",\"toolCalls\":[]}\n```"
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","thinking":"I should answer, but only thinking is emitted."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-blank-final", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Read the status and confirm it."},
		},
	})

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	got := detail.Turns[1].Content[0].Text
	if !strings.Contains(got, "Atelier harness notice: the response model returned no content") {
		t.Fatalf("assistant content = %q, want harness notice in the harness's own voice", got)
	}
	if !strings.Contains(got, "`read_file` completed") || !strings.Contains(got, "status.txt") {
		t.Fatalf("assistant content = %q, want read_file outcome in the notice", got)
	}
}

func TestHarnessCanRequestSecondToolRound(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(config.Tools.Filesystem.Root, "notes.txt"), []byte("Second round found this."), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	nonStreamCount := 0
	var responseSystem string
	var streamMessages []any
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			nonStreamCount++
			if nonStreamCount == 1 {
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"Discover and read the workspace notes.","reason":"The user asked to use workspace notes."}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			prepCalls++
			body := "{\"model\":\"harness-model\",\"message\":{\"role\":\"assistant\",\"content\":\"```json\\n{\\\"brief\\\":\\\"List workspace files first.\\\",\\\"needsTools\\\":true,\\\"reason\\\":\\\"Need to discover file names.\\\",\\\"toolCalls\\\":[{\\\"name\\\":\\\"list_files\\\",\\\"path\\\":\\\".\\\"}]}\\n```\"},\"done\":true,\"done_reason\":\"stop\",\"eval_count\":2}"
			if prepCalls == 2 {
				body = "{\"model\":\"harness-model\",\"message\":{\"role\":\"assistant\",\"content\":\"```json\\n{\\\"brief\\\":\\\"Read notes.txt before answering.\\\",\\\"needsTools\\\":true,\\\"reason\\\":\\\"The file list revealed notes.txt.\\\",\\\"toolCalls\\\":[{\\\"name\\\":\\\"read_file\\\",\\\"path\\\":\\\"notes.txt\\\"}]}\\n```\"},\"done\":true,\"done_reason\":\"stop\",\"eval_count\":2}"
			}
			if prepCalls >= 3 {
				body = "{\"model\":\"harness-model\",\"message\":{\"role\":\"assistant\",\"content\":\"```json\\n{\\\"brief\\\":\\\"Answer from the notes.txt content in the tool observations.\\\",\\\"needsTools\\\":false,\\\"reason\\\":\\\"The notes content is sufficient.\\\",\\\"toolCalls\\\":[]}\\n```\"},\"done\":true,\"done_reason\":\"stop\",\"eval_count\":2}"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}
		messages := payload["messages"].([]any)
		streamMessages = messages
		systemMessage := messages[0].(map[string]any)
		responseSystem, _ = systemMessage["content"].(string)
		body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Second round answer."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	app.runChatStream(context.Background(), "request-second-round", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Use the workspace notes"},
		},
	})
	if prepCalls != 3 {
		t.Fatalf("harness prep calls = %d, want two tool rounds and a closing round", prepCalls)
	}
	if strings.Contains(responseSystem, "Second round found this.") {
		t.Fatalf("response system embeds tool output: %q", responseSystem)
	}
	observations := ""
	for _, message := range streamMessages {
		typed := message.(map[string]any)
		content, _ := typed["content"].(string)
		if typed["role"] == "user" && strings.Contains(content, "[Tool observations]") {
			observations += content
		}
	}
	if !strings.Contains(observations, "Second round found this.") {
		t.Fatalf("tool observations = %q, want second round file content", observations)
	}
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	harnessRun := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	loop := harnessRun["loop"].(map[string]any)
	if loop["iterations"] != float64(3) {
		t.Fatalf("loop = %+v, want 3 iterations", loop)
	}
	var toolSteps []map[string]any
	for _, raw := range harnessRun["steps"].([]any) {
		step := raw.(map[string]any)
		if step["kind"] == "tool_call" {
			toolSteps = append(toolSteps, step)
		}
	}
	if len(toolSteps) != 2 {
		t.Fatalf("tool steps = %+v, want one step per tool round", toolSteps)
	}
	if toolSteps[0]["iteration"] != float64(1) || toolSteps[1]["iteration"] != float64(2) {
		t.Fatalf("tool step iterations = %v and %v, want rounds 1 and 2", toolSteps[0]["iteration"], toolSteps[1]["iteration"])
	}
	firstActivities := toolSteps[0]["tools"].([]any)
	secondActivities := toolSteps[1]["tools"].([]any)
	if len(firstActivities) != 1 || len(secondActivities) != 1 {
		t.Fatalf("tool activities per round = %d and %d, want one each", len(firstActivities), len(secondActivities))
	}
	if name, _ := firstActivities[0].(map[string]any)["name"].(string); name != "list_files" {
		t.Fatalf("first round activity = %+v, want list_files", firstActivities[0])
	}
	if name, _ := secondActivities[0].(map[string]any)["name"].(string); name != "read_file" {
		t.Fatalf("second round activity = %+v, want read_file", secondActivities[0])
	}
}

func TestHarnessGeneratesImageViaPlannedTool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Ollama.Models.Image = "image-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	imageCalls := 0
	nonStreamCount := 0
	var streamMessages []any
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/generate":
			imageCalls++
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("image request body is not JSON: %v", err)
			}
			if payload["model"] != "image-model" {
				t.Fatalf("image request model = %q, want configured image-model", payload["model"])
			}
			if payload["prompt"] != "a small house with a red roof" {
				t.Fatalf("image request prompt = %q, want planner tool prompt", payload["prompt"])
			}
			body := `{"model":"image-model","image":"iVBORw0KGgo=","done":true}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate an image of a small house.","reason":"The user asked for an image."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				prepCalls++
				body := `{"brief":"Generate the requested image and confirm it briefly.","needsTools":true,"reason":"The user asked for an image, which requires the image tool.","toolCalls":[{"name":"generate_image","content":"a small house with a red roof"}]}`
				if prepCalls > 1 {
					body = `{"brief":"The image was generated; confirm it briefly for the user.","needsTools":false,"reason":"The image tool already produced the artifact.","toolCalls":[]}`
				}
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(body) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			streamMessages = payload["messages"].([]any)
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the small house you asked for."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-image-tool", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create an image of a small house"},
		},
	})

	if prepCalls != 2 || imageCalls != 1 {
		t.Fatalf("provider calls prep=%d image=%d, want planner round, image tool, closing round", prepCalls, imageCalls)
	}
	lastStreamMessage := streamMessages[len(streamMessages)-1].(map[string]any)
	if lastStreamMessage["role"] != "user" {
		t.Fatalf("last stream message = %+v, want user-role tool evidence", lastStreamMessage)
	}
	observation, _ := lastStreamMessage["content"].(string)
	if !strings.Contains(observation, "generate_image") || !strings.Contains(observation, `"count":1`) {
		t.Fatalf("tool observation = %q, want image generation summary", observation)
	}
	if strings.Contains(observation, "iVBOR") {
		t.Fatalf("tool observation leaked base64 image data: %q", observation)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turn count = %d, want user and assistant", len(detail.Turns))
	}
	assistant := detail.Turns[1]
	if got := assistant.Content[0].Text; got != "Here is the small house you asked for." {
		t.Fatalf("assistant text = %q, want final model confirmation", got)
	}
	images := historyImagesForTest(assistant.Content)
	if len(images) != 1 {
		t.Fatalf("assistant image content = %+v, want one image artifact", assistant.Content)
	}
	if assistant.Model != "chat-box-model" {
		t.Fatalf("assistant turn model = %q, want final primary model", assistant.Model)
	}
	tool, ok := assistant.ProviderResponse["tool"].(map[string]any)
	if !ok || tool["name"] != "image_generation" || tool["model"] != "image-model" {
		t.Fatalf("assistant provider tool = %+v, want image_generation via image-model", assistant.ProviderResponse["tool"])
	}
	harnessRun := assistant.ProviderResponse["harnessRun"].(map[string]any)
	toolStep := harnessStepByKind(t, harnessRun["steps"].([]any), "tool_call")
	activities := toolStep["tools"].([]any)
	activity := activities[0].(map[string]any)
	if activity["name"] != "generate_image" || activity["status"] != "completed" {
		t.Fatalf("tool activity = %+v, want completed generate_image", activity)
	}
}

// TestGenerationModeRequiresToolCall is the unit guard for conv_7832ea8b: a
// generation-mode turn (image/video/audio) triaged to tools must not be
// declined outright by the planner. A plan with no tool call is a correction,
// not a valid "no tools needed" outcome — but only before any tool has run.
func TestGenerationModeRequiresToolCall(t *testing.T) {
	emptyPlan := HarnessToolPlan{NeedsTools: false, ToolCalls: nil}
	for _, mode := range []string{"image", "video", "audio"} {
		if msg := generationModeRequiresToolCall(mode, emptyPlan, nil); msg == "" {
			t.Errorf("responseMode=%q with no tool calls and no prior results must yield a correction", mode)
		}
	}
	// Non-generation modes are unaffected: the planner may legitimately decline.
	if msg := generationModeRequiresToolCall("text", emptyPlan, nil); msg != "" {
		t.Errorf("text mode must not be forced to emit a tool call: %q", msg)
	}
	// A plan that already includes a call needs no correction.
	planWithCall := HarnessToolPlan{NeedsTools: true, ToolCalls: []HarnessToolCall{{Name: "generate_image"}}}
	if msg := generationModeRequiresToolCall("image", planWithCall, nil); msg != "" {
		t.Errorf("image plan with a call must not be corrected: %q", msg)
	}
	// Once a tool has produced output this turn, the planner may close the loop.
	prior := []HarnessToolResult{{Name: "generate_image", Status: "completed"}}
	if msg := generationModeRequiresToolCall("image", emptyPlan, prior); msg != "" {
		t.Errorf("image turn with prior results must allow the planner to close: %q", msg)
	}
}

// TestTriageTaskRequiresToolCall is the unit guard for conv_536c4186a526032430fdda6d:
// an "Extract audio from this." turn triaged correctly (toolTask "extract_audio"),
// but the planner closed the loop with zero calls — its brief claimed "the tool
// call extract_audio was already requested by the triage and is being executed",
// misreading the routing request as an executed call. The loop broke silently and
// the final model, blind to both the attachment and the planner's brief, answered
// with a DIY ffmpeg tutorial. A text-mode toolTask that names a registry tool must
// correct a no-call plan the way a generation responseMode does.
func TestTriageTaskRequiresToolCall(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		{Name: "extract_audio"},
		{Name: "split_video"},
	})
	emptyPlan := HarnessToolPlan{NeedsTools: false, ToolCalls: nil}
	// The exact conv_536c4186a526032430fdda6d toolTask: the correction must
	// name the tool triage requested.
	msg := triageTaskRequiresToolCall("extract_audio", emptyPlan, nil, registry)
	if msg == "" {
		t.Fatal("a toolTask naming extract_audio with no tool calls must yield a correction")
	}
	if !strings.Contains(msg, "extract_audio") || !strings.Contains(msg, "routing instruction") {
		t.Errorf("correction must name the triage-requested tool and teach the contract, got %q", msg)
	}
	// Prose toolTasks that echo the tool name fire the same way.
	if msg := triageTaskRequiresToolCall("Extract the audio track from the attached clip with extract_audio.", emptyPlan, nil, registry); msg == "" {
		t.Error("a prose toolTask naming the tool must yield a correction")
	}
	// A task naming no registry tool is free routing guidance, not a forced call.
	if msg := triageTaskRequiresToolCall("gather facts about the attached clip", emptyPlan, nil, registry); msg != "" {
		t.Errorf("a toolTask naming no registry tool must not force a call: %q", msg)
	}
	// A plan that already includes a call needs no correction.
	planWithCall := HarnessToolPlan{NeedsTools: true, ToolCalls: []HarnessToolCall{{Name: "extract_audio"}}}
	if msg := triageTaskRequiresToolCall("extract_audio", planWithCall, nil, registry); msg != "" {
		t.Errorf("a plan with the requested call must not be corrected: %q", msg)
	}
	// Once a tool has produced output this turn, the planner may close the loop.
	prior := []HarnessToolResult{{Name: "extract_audio", Status: "completed"}}
	if msg := triageTaskRequiresToolCall("extract_audio", emptyPlan, prior, registry); msg != "" {
		t.Errorf("a turn with prior results must allow the planner to close: %q", msg)
	}
	// Fail-safe triage and explicit-skill turns carry no toolTask: never forced.
	if msg := triageTaskRequiresToolCall("", emptyPlan, nil, registry); msg != "" {
		t.Errorf("an empty toolTask (fail-safe/explicit-skill) must not force a call: %q", msg)
	}
	// A tool outside the registry (e.g. ffmpeg missing, so its tools are
	// ungated from the catalog) cannot be forced — the install-note path owns it.
	if msg := triageTaskRequiresToolCall("burn_subtitles", emptyPlan, nil, registry); msg != "" {
		t.Errorf("a toolTask naming an unregistered tool must not force a call: %q", msg)
	}
	// Whole-word matching: extract_audio inside a longer snake_case token is
	// not the tool being named.
	if msg := triageTaskRequiresToolCall("never call use_extract_audio_first", emptyPlan, nil, registry); msg != "" {
		t.Errorf("a tool name embedded in a longer identifier must not match: %q", msg)
	}
}

// TestPlannerSystemPromptTeachesTriageTaskContract pins the prompt-side teaching
// for the same conv: the toolTask section must state that triage runs no tools
// itself, so the planner cannot read the routing request as an executed call.
func TestPlannerSystemPromptTeachesTriageTaskContract(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig())
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "Extract audio from this."}}}
	registry := newHarnessToolRegistry([]HarnessToolDefinition{{Name: "extract_audio"}})
	for _, prompt := range []string{
		engine.plannerSystemPrompt(registry, req, nil, "extract_audio", "text", false),
		engine.plannerSystemPromptNative(registry, req, nil, "extract_audio", "text", false),
	} {
		if !strings.Contains(prompt, "Triage runs no tools itself") {
			t.Errorf("planner prompt must teach that the toolTask is not an executed call, got %q", prompt[:min(len(prompt), 400)])
		}
	}
	// Without a toolTask the teaching line stays out.
	prompt := engine.plannerSystemPrompt(registry, req, nil, "", "text", false)
	if strings.Contains(prompt, "Triage runs no tools itself") {
		t.Error("planner prompt without a toolTask must not carry the triage-contract line")
	}
}

func TestGenerationPlanningExhaustedNotice(t *testing.T) {
	// Each generation mode names its media type and states nothing was generated.
	cases := map[string]string{
		"image": "image",
		"video": "video",
		"audio": "audio clip",
	}
	for mode, media := range cases {
		got := generationPlanningExhaustedNotice(mode)
		if !strings.Contains(got, media) {
			t.Errorf("responseMode=%q: notice %q must name the media type %q", mode, got, media)
		}
		if !strings.Contains(got, "no "+media+" was generated") {
			t.Errorf("responseMode=%q: notice %q must state no %s was generated", mode, got, media)
		}
	}
	// A non-generation mode falls back to a generic "media" label rather than
	// crashing, so the helper is safe to call with any responseMode.
	if got := generationPlanningExhaustedNotice("text"); !strings.Contains(got, "media") {
		t.Errorf("text mode notice %q should fall back to a generic media label", got)
	}
}

// TestPlannerCorrectionPromptForNonJSON is the guard for conv_85c18bae: when the
// planner emitted code/call syntax (tool_code, print(...)) instead of JSON, the
// correction must be emphatic about format — naming the forbidden dialects and
// demanding only the JSON object. A vague "not a valid plan" left a weak model
// free to repeat the dialect for three rounds.
func TestPlannerCorrectionPromptForNonJSON(t *testing.T) {
	parseErrs := []string{"plan JSON could not be parsed: invalid character 'T' looking for beginning of value"}
	prompt := plannerCorrectionPrompt(parseErrs)
	for _, want := range []string{"was not JSON", "Do NOT emit code", "ONLY the JSON object", "toolCalls"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("correction for non-JSON plan missing %q: %q", want, prompt)
		}
	}
}

// TestPlannerCorrectionPromptTruncationTakesPrecedence covers the conflict
// resolution: a response that hit the output limit AND wasn't JSON gets the
// truncation message (the more actionable cause), not the format-emphatic one.
func TestPlannerCorrectionPromptTruncationTakesPrecedence(t *testing.T) {
	errs := []string{
		"the plan response hit the output token limit and was cut off; return a shorter plan",
		"plan JSON could not be parsed: unexpected end of JSON input",
	}
	prompt := plannerCorrectionPrompt(errs)
	if !strings.Contains(prompt, "not a valid tool plan") {
		t.Errorf("truncated response must use the standard correction: %q", prompt)
	}
	if !strings.Contains(prompt, "shorter plan") {
		t.Errorf("truncated response correction must mention the shorter-plan remedy: %q", prompt)
	}
	// It must not lead with the non-JSON format demand when truncation is present.
	if strings.HasPrefix(strings.TrimSpace(prompt), "Your previous response was not JSON") {
		t.Errorf("truncation must take precedence over the format-emphatic message: %q", prompt)
	}
}

// TestPlannerCorrectionPromptForFieldErrors covers the normal case: a valid JSON
// object with wrong/missing fields gets the standard validation feedback.
func TestPlannerCorrectionPromptForFieldErrors(t *testing.T) {
	errs := []string{"brief is required", "toolCalls must include at least one call when needsTools is true"}
	prompt := plannerCorrectionPrompt(errs)
	if !strings.Contains(prompt, "not a valid tool plan") {
		t.Errorf("field-error correction must use the standard message: %q", prompt)
	}
	if !strings.Contains(prompt, "brief is required") {
		t.Errorf("field-error correction must list the specific errors: %q", prompt)
	}
}

// imageGenerationTestRegistry builds a registry whose catalog includes
// generate_image, so dialect-recovery tests can exercise that tool name.
func imageGenerationTestRegistry() HarnessToolRegistry {
	config := defaultAppConfig()
	config.Providers.Ollama.Models.Image = "image-model"
	return defaultHarnessToolRegistry(context.Background(), config, nil)
}

// TestParseRecoversGeminiToolCodeDialect reproduces conv_f1afe11a: Gemini via
// OpenRouter persists in its native "code execution" dialect — a JSON array of
// {"tool_code": "print(atelier_tools.generate_image(prompt='...', aspect_ratio='16:9'))"}
// — instead of the {brief,needsTools,reason,toolCalls} schema, ignoring the
// json_schema and correction messages. The parser must recover the calls from
// that dialect rather than failing the turn.
func TestParseRecoversGeminiToolCodeDialect(t *testing.T) {
	registry := imageGenerationTestRegistry()
	// Verbatim shape from conv_f1afe11a (atelier_tools prefix, Python kwargs).
	content := `[{"tool_code": "print(atelier_tools.generate_image(prompt='a tomb at dawn', negative_prompt='text, watermark', aspect_ratio='16:9', seed=1234))"}]`
	plan, errs := parseHarnessToolPlanWithRegistry(content, registry)
	if len(errs) != 0 {
		t.Fatalf("expected clean recovery from tool_code dialect, got errors: %v", errs)
	}
	if len(plan.ToolCalls) != 1 {
		t.Fatalf("toolCalls = %d, want 1 recovered call", len(plan.ToolCalls))
	}
	call := plan.ToolCalls[0]
	if call.Name != "generate_image" {
		t.Errorf("name = %q, want generate_image", call.Name)
	}
	if call.Content != "a tomb at dawn" {
		t.Errorf("content = %q, want the prompt mapped from the 'prompt' kwarg", call.Content)
	}
	if call.NegativePrompt != "text, watermark" {
		t.Errorf("negativePrompt = %q, want mapped from 'negative_prompt'", call.NegativePrompt)
	}
	if call.AspectRatio != "16:9" {
		t.Errorf("aspectRatio = %q, want mapped from 'aspect_ratio'", call.AspectRatio)
	}
}

// TestApplyKwargsMapsResolution covers the resolution kwarg in the Gemini
// tool_code dialect. applyKwargs is the pure mapper that turns Python-style
// kwargs (e.g. resolution='1080p') into HarnessToolCall fields; resolution is
// planner-only, so this dialect is one of the two paths it flows through (the
// other being native tool-calling). Tested directly rather than through the
// dialect-recovery wrapper so it doesn't depend on generate_video being a
// registered (key-gated) tool — the wrapper's name-resolution is already
// exercised by TestParseRecoversGeminiToolCodeDialect above.
func TestApplyKwargsMapsResolution(t *testing.T) {
	var call HarnessToolCall
	applyKwargs(&call, "prompt='a city at night', resolution='1080p'")
	if call.Content != "a city at night" {
		t.Errorf("content = %q, want mapped from 'prompt'", call.Content)
	}
	if call.Resolution != "1080p" {
		t.Errorf("resolution = %q, want mapped from 'resolution' kwarg", call.Resolution)
	}
}

// TestParseRecoversMultipleToolCodeCalls covers the two-image case: the dialect
// can carry more than one call, and both must be recovered in order. Both
// Python-style (aspect_ratio) and JSON-style (aspectRatio) kwargs appear.
func TestParseRecoversMultipleToolCodeCalls(t *testing.T) {
	registry := imageGenerationTestRegistry()
	content := "print(generate_image(prompt='first', aspect_ratio='16:9'))\n" +
		"print(generate_image(prompt='second', aspectRatio='9:16'))"
	plan, errs := parseHarnessToolPlanWithRegistry(content, registry)
	if len(errs) != 0 {
		t.Fatalf("expected clean recovery, got errors: %v", errs)
	}
	if len(plan.ToolCalls) != 2 {
		t.Fatalf("toolCalls = %d, want 2 recovered calls", len(plan.ToolCalls))
	}
	if plan.ToolCalls[0].AspectRatio != "16:9" || plan.ToolCalls[1].AspectRatio != "9:16" {
		t.Errorf("aspectRatios = %q / %q, want 16:9 then 9:16", plan.ToolCalls[0].AspectRatio, plan.ToolCalls[1].AspectRatio)
	}
	if plan.ToolCalls[0].Content != "first" || plan.ToolCalls[1].Content != "second" {
		t.Errorf("contents = %q / %q, want first/second", plan.ToolCalls[0].Content, plan.ToolCalls[1].Content)
	}
}

// TestParseIgnoresNonToolCallsInDialect ensures the recovery only picks up names
// that are real tools. A bare print(...) or len(...) in prose must not become a
// spurious tool call, and content with no tool call falls through to the normal
// parse-failure path.
func TestParseIgnoresNonToolCallsInDialect(t *testing.T) {
	registry := imageGenerationTestRegistry()
	// "print" and "len" are not tools; recovery finds nothing.
	plan, errs := parseHarnessToolPlanWithRegistry("print(len('x'))", registry)
	if len(plan.ToolCalls) != 0 {
		t.Fatalf("non-tool calls must not be recovered: %+v", plan.ToolCalls)
	}
	if len(errs) == 0 {
		t.Fatalf("content with no recoverable tool call must fall through to a parse error")
	}
}

// TestHarnessRetriesWhenPlannerDeclinesImageTools reproduces conv_7832ea8b: an
// image-mode turn where the planner returns needsTools:false on round 1. The
// harness must feed that back as a correction and retry, not silently break with
// zero output. On retry the planner emits the generate_image call.
func TestHarnessRetriesWhenPlannerDeclinesImageTools(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Ollama.Models.Image = "image-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	planningRounds := 0
	imageCalls := 0
	nonStreamCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/generate":
			imageCalls++
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"image-model","image":"iVBORw0KGgo=","done":true}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate an image of a cat.","reason":"The user asked for an image."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				planningRounds++
				// Round 1: decline tools (the conv_7832ea8b defect). Round 2,
				// after the correction, emit the generate_image call. Round 3,
				// once the image exists, close the loop.
				var plan string
				switch planningRounds {
				case 1:
					plan = `{"brief":"No tools needed.","needsTools":false,"reason":"The model can describe the image.","toolCalls":[]}`
				case 2:
					plan = `{"brief":"Generate the image.","needsTools":true,"reason":"An image tool call is required.","toolCalls":[{"name":"generate_image","content":"a cat"}]}`
				default:
					plan = `{"brief":"The image was generated.","needsTools":false,"reason":"The artifact exists.","toolCalls":[]}`
				}
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the cat."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-retry", ChatRequest{
		BaseURL:  "http://ollama.test",
		Model:    "chat-box-model",
		Messages: []ChatMessage{{Role: "user", Content: "Create an image of a cat"}},
	})

	// The planner was retried (round 1 declined, round 2 emitted the call), and
	// the image tool actually ran — instead of silently breaking at round 1.
	if planningRounds < 2 {
		t.Fatalf("planningRounds = %d, want the planner retried after declining tools", planningRounds)
	}
	if imageCalls != 1 {
		t.Fatalf("imageCalls = %d, want the generate_image call to have run after the retry", imageCalls)
	}
}

func TestStreamChatReturnsConversationAfterPendingTurn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-model"
	config.Providers.Ollama.Models.Harness = "chat-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(`{"model":"chat-model","message":{"role":"assistant","content":"Proceed normally."},"done":true}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}
		body := fmt.Sprintln(`{"model":"chat-model","message":{"role":"assistant","content":"Later."},"done":false}`) +
			fmt.Sprintln(`{"model":"chat-model","done":true,"done_reason":"stop","eval_count":1}`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	start, err := app.StreamChat(ChatRequest{
		RequestID: "request-immediate",
		BaseURL:   "http://ollama.test",
		Model:     "chat-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Start now"},
		},
	})
	if err != nil {
		t.Fatalf("StreamChat returned error: %v", err)
	}
	if start.RequestID != "request-immediate" {
		t.Fatalf("request id = %q, want request-immediate", start.RequestID)
	}
	if strings.TrimSpace(start.ConversationID) == "" {
		t.Fatal("StreamChat returned empty conversation id")
	}

	detail, err := getConversation(config.Storage, start.ConversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) == 0 {
		t.Fatal("conversation has no pending user turn")
	}
	if got := detail.Turns[0].Content[0].Text; got != "Start now" {
		t.Fatalf("pending user text = %q, want Start now", got)
	}
	waitForStreamCleanup(t, app, start.RequestID)
}

func TestHarnessStartChatTurnRecordsUserBeforeAssistant(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	engine := newHarnessEngine(config)
	req := ChatRequest{
		Model: "chat-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Start immediately"},
		},
	}
	conversationID, _, _, _, err := engine.StartChatTurn(req)
	if err != nil {
		t.Fatalf("StartChatTurn returned error: %v", err)
	}
	conversations, err := listConversations(storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 1 || conversations[0].ID != conversationID {
		t.Fatalf("conversations = %+v, want started conversation %s", conversations, conversationID)
	}
	detail, err := getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) != 1 || detail.Turns[0].Role != "user" {
		t.Fatalf("turns after start = %+v, want one user turn", detail.Turns)
	}

	run := fallbackHarnessRun("chat-model", "stop", 2)
	if err := engine.SaveAssistantTurn(conversationID, "Done later.", "", "chat-model", "ollama", "stop", 2, run); err != nil {
		t.Fatalf("SaveAssistantTurn returned error: %v", err)
	}
	detail, err = getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation after assistant returned error: %v", err)
	}
	if len(detail.Turns) != 2 || detail.Turns[1].Role != "assistant" {
		t.Fatalf("turns after assistant = %+v, want user and assistant", detail.Turns)
	}
}

func TestWriteChatConversationPersistsInputImages(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	const pngDataURL = "data:image/png;base64,iVBORw0KGgo="
	conversationID, err := writeChatConversation(
		config,
		ChatRequest{
			Model: "chat-model",
			Messages: []ChatMessage{
				{Role: "user", Content: "Describe this image", Images: []string{pngDataURL}},
			},
		},
		"It is a tiny png.",
		"",
		"chat-model",
		"ollama",
		"stop",
		4,
		"Image Description",
		fallbackHarnessRun("chat-model", "stop", 4),
	)
	if err != nil {
		t.Fatalf("writeChatConversation returned error: %v", err)
	}

	detail, err := getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if detail.Conversation.Stats.ArtifactCount != 1 {
		t.Fatalf("artifact count = %d, want 1", detail.Conversation.Stats.ArtifactCount)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turn count = %d, want 2", len(detail.Turns))
	}
	userContent := detail.Turns[0].Content
	if len(userContent) != 2 {
		t.Fatalf("user content count = %d, want text and image", len(userContent))
	}
	imageContent := userContent[1]
	if imageContent.Type != "image" {
		t.Fatalf("image content type = %q, want image", imageContent.Type)
	}
	if !strings.HasPrefix(imageContent.Path, "artifacts/img_") || !strings.HasSuffix(imageContent.Path, ".png") {
		t.Fatalf("image path = %q, want a globally unique img_<hex>.png artifact path", imageContent.Path)
	}
	if imageContent.MimeType != "image/png" {
		t.Fatalf("image mime type = %q, want image/png", imageContent.MimeType)
	}
	if !strings.HasPrefix(imageContent.Text, "/atelier-artifact/") {
		t.Fatalf("hydrated image text = %q, want /atelier-artifact/ URL", imageContent.Text)
	}
}

// minimalPNG is a 1×1 PNG used by readArtifactAsDataURL tests. The data URL
// form decodes to these exact bytes.
var minimalPNG = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x60, 0x00, 0x00, 0x00, 0x00, 0x02, 0x00, 0x01, 0xE2, 0x21, 0xBC, 0x33,
	0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82}

// writeConversationWithUserImage persists a conversation whose first turn is a
// user message with an attached PNG, returning the storage and conversationID
// for follow-up assertions. Shared by the readArtifactAsDataURL and
// latestAttachedImageForTurn tests.
func writeConversationWithUserImage(t *testing.T) (ConfigStorage, string) {
	t.Helper()
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}
	pngDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(minimalPNG)
	conversationID, err := writeChatConversation(
		config,
		ChatRequest{
			Model: "chat-model",
			Messages: []ChatMessage{
				{Role: "user", Content: "Here's an image", Images: []string{pngDataURL}},
			},
		},
		"Got it.",
		"",
		"chat-model",
		"ollama",
		"stop",
		4,
		"Image Test",
		fallbackHarnessRun("chat-model", "stop", 4),
	)
	if err != nil {
		t.Fatalf("writeChatConversation returned error: %v", err)
	}
	return storage, conversationID
}

// TestReadArtifactAsDataURL covers resolving a persisted input-image artifact
// back to a data URL — the re-hydration path used when a tool runs on a turn
// whose image was attached in an earlier turn. Round-trips through
// decodeImagePayload to confirm the bytes survive.
func TestReadArtifactAsDataURL(t *testing.T) {
	storage, conversationID := writeConversationWithUserImage(t)
	detail, err := getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) == 0 || len(detail.Turns[0].Content) < 2 {
		t.Fatalf("turns = %+v, want a user turn with text+image", detail.Turns)
	}
	// getConversation hydrates the Text field to an /atelier-artifact URL but
	// leaves Path as the original relative artifact path — that's what the
	// helper reads. Pick the image content entry.
	var imageContent HistoryContent
	for _, c := range detail.Turns[0].Content {
		if c.Type == "image" {
			imageContent = c
			break
		}
	}
	if imageContent.Path == "" {
		t.Fatalf("no image content with a Path in user turn: %+v", detail.Turns[0].Content)
	}
	dataURL, err := readArtifactAsDataURL(storage, conversationID, imageContent)
	if err != nil {
		t.Fatalf("readArtifactAsDataURL returned error: %v", err)
	}
	if !strings.HasPrefix(dataURL, "data:image/png;base64,") {
		t.Fatalf("dataURL = %q, want a png data URL", dataURL)
	}
	// Round-trip: the produced data URL must decode back to the original bytes.
	data, _, err := decodeImagePayload(dataURL)
	if err != nil {
		t.Fatalf("decodeImagePayload(dataURL) returned error: %v", err)
	}
	if !bytes.Equal(data, minimalPNG) {
		t.Fatalf("round-trip bytes do not match the original PNG (got %d bytes, want %d)", len(data), len(minimalPNG))
	}
}

// TestHistoryContentForMessagePersistsAudio covers the audio input persistence
// path: a user message carrying a data:audio/wav data URL must write a .wav
// artifact and emit a HistoryContent{Type:"audio"} entry whose Path resolves
// back to the original bytes via decodeAudioPayload. This is the round-trip a
// post-switch retry relies on to re-read an audio attachment from history.
func TestHistoryContentForMessagePersistsAudio(t *testing.T) {
	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x00\x00\x00\x00")
	if !isAudioBytes(wavBytes) {
		t.Fatalf("wavBytes must look like audio to isAudioBytes for this test to be meaningful")
	}
	dataURL := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wavBytes)

	artifactsDir := t.TempDir()
	contents, _, err := historyContentForMessage(ChatMessage{
		Role:    "user",
		Content: "transcribe this",
		Audios:  []string{dataURL},
	}, artifactsDir, AppConfig{})
	if err != nil {
		t.Fatalf("historyContentForMessage returned error: %v", err)
	}

	var audioEntry HistoryContent
	for _, c := range contents {
		if c.Type == "audio" {
			audioEntry = c
		}
	}
	if audioEntry.Path == "" {
		t.Fatalf("no audio content entry persisted: %+v", contents)
	}
	if !strings.HasSuffix(audioEntry.Path, ".wav") {
		t.Errorf("audio artifact path = %q, want a .wav extension", audioEntry.Path)
	}

	// The written artifact must exist on disk and decode back to the original bytes.
	absPath := filepath.Join(artifactsDir, filepath.Base(audioEntry.Path))
	written, err := os.ReadFile(absPath)
	if err != nil {
		t.Fatalf("audio artifact was not written: %v", err)
	}
	if !bytes.Equal(written, wavBytes) {
		t.Fatalf("written bytes (%d) do not match the input WAV (%d)", len(written), len(wavBytes))
	}
	decoded, ext, err := decodeAudioPayload(dataURL)
	if err != nil {
		t.Fatalf("decodeAudioPayload(dataURL) returned error: %v", err)
	}
	if ext != ".wav" {
		t.Errorf("decodeAudioPayload extension = %q, want .wav", ext)
	}
	if !bytes.Equal(decoded, wavBytes) {
		t.Fatalf("decodeAudioPayload bytes do not match the input WAV")
	}
}

// TestReadArtifactAsDataURLMissingFile confirms a missing artifact surfaces an
// error rather than panicking — the harness swallows this and falls back to the
// empty-AttachedImage path.
func TestReadArtifactAsDataURLMissingFile(t *testing.T) {
	storage, conversationID := writeConversationWithUserImage(t)
	// A content entry pointing at a nonexistent artifact path.
	content := HistoryContent{Type: "image", Path: "artifacts/does-not-exist.png", MimeType: "image/png"}
	if _, err := readArtifactAsDataURL(storage, conversationID, content); err == nil {
		t.Fatal("readArtifactAsDataURL with missing file returned nil error, want an error")
	}
}

// TestLatestUserImagesReturnsAllAttachments is the regression guard for the
// multi-image plumbing: the most recent user message's images must ALL be
// returned in attach order, not just the first. Before widening to a slice,
// latestUserImage returned only the first and silently dropped the rest — the
// upstream collapse that prevented multi-image video/edit entirely.
func TestLatestUserImagesReturnsAllAttachments(t *testing.T) {
	messages := []ChatMessage{
		{Role: "assistant", Content: "earlier turn"},
		{Role: "user", Content: "old turn", Images: []string{"data:image/png;base64,OLD"}},
		{Role: "assistant", Content: "reply"},
		{Role: "user", Content: "blend these", Images: []string{
			"data:image/png;base64,AAA",
			"data:image/png;base64,BBB",
			"data:image/png;base64,CCC",
		}},
	}
	got := latestUserImages(messages)
	if len(got) != 3 {
		t.Fatalf("expected 3 images from the most recent user message, got %d (%v)", len(got), got)
	}
	want := []string{"data:image/png;base64,AAA", "data:image/png;base64,BBB", "data:image/png;base64,CCC"}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("images[%d] = %q, want %q (attach order must be preserved)", i, got[i], w)
		}
	}
}

// TestLatestUserImagesEmptyAndWhitespace verifies that empty/whitespace image
// entries are filtered out and that a turn with no images returns nil.
func TestLatestUserImagesEmptyAndWhitespace(t *testing.T) {
	if got := latestUserImages(nil); got != nil {
		t.Errorf("nil messages: got %v, want nil", got)
	}
	if got := latestUserImages([]ChatMessage{{Role: "user", Content: "no images"}}); got != nil {
		t.Errorf("no-images turn: got %v, want nil", got)
	}
	got := latestUserImages([]ChatMessage{{
		Role: "user", Images: []string{"  ", "", "data:image/png;base64,AAA"},
	}})
	if len(got) != 1 || got[0] != "data:image/png;base64,AAA" {
		t.Errorf("filtered: got %v, want just the one non-empty image", got)
	}
}

// TestLatestAttachedImageForTurn covers the three branches: current-turn image
// wins, history fallback when current turn has none, and empty when neither.
func TestLatestAttachedImageForTurn(t *testing.T) {
	storage, conversationID := writeConversationWithUserImage(t)

	// Branch 1: a current-turn attachment is returned directly, no history read.
	currentImage := "data:image/png;base64,AAAA"
	req := ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "now upscale it again", Images: []string{currentImage}},
		},
	}
	if got := latestAttachedImagesForTurn(req, storage); len(got) != 1 || got[0] != currentImage {
		t.Errorf("current-turn branch: got %v, want [%q]", got, currentImage)
	}

	// Branch 2: no current attachment — falls back to the most recent
	// user-image in history (the PNG written by writeConversationWithUserImage).
	req = ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "upscale it 2x"}, // no Images
		},
	}
	got := latestAttachedImagesForTurn(req, storage)
	if len(got) == 0 {
		t.Fatal("history-fallback branch: got empty, want the re-hydrated data URL")
	}
	if !strings.HasPrefix(got[0], "data:image/png;base64,") {
		t.Errorf("history-fallback branch: got %q, want a png data URL", got[0])
	}

	// Branch 3: no current attachment and no user-image in history → empty.
	// Use a fresh conversationID with no turns on disk.
	req = ChatRequest{
		ConversationID: "conv_nonexistent_for_fallback",
		Messages: []ChatMessage{
			{Role: "user", Content: "upscale it 2x"},
		},
	}
	if got := latestAttachedImagesForTurn(req, storage); len(got) != 0 {
		t.Errorf("empty-history branch: got %v, want empty", got)
	}

	// Branch 4: empty ConversationID → empty (no history to consult).
	if got := latestAttachedImagesForTurn(ChatRequest{}, storage); len(got) != 0 {
		t.Errorf("empty-conversationID branch: got %v, want empty", got)
	}
}

// writeConversationWithImageAndVideo persists a conversation shaped like a
// real animate-then-edit session: a user turn, an assistant turn carrying a
// model-generated image artifact, and an assistant turn carrying a
// model-generated video artifact. imageNewest controls which of the two
// artifacts ends up most recent, mirroring the two orderings a follow-up
// turn can meet (conv_150c5923a5c31be0cda40397 had the image newest;
// the inverse exercises video-extend).
func writeConversationWithImageAndVideo(t *testing.T, imageNewest bool) (ConfigStorage, string) {
	t.Helper()
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}
	run := fallbackHarnessRun("chat-model", "stop", 0)
	conversationID, err := writeChatConversation(
		config,
		ChatRequest{Model: "chat-model", Messages: []ChatMessage{{Role: "user", Content: "make the watercolour"}}},
		"Here it is.", "", "chat-model", "ollama", "stop", 4, "Media Test", run,
	)
	if err != nil {
		t.Fatalf("writeChatConversation returned error: %v", err)
	}
	appendImage := func() {
		png := "data:image/png;base64," + base64.StdEncoding.EncodeToString(minimalPNG)
		if err := appendChatAssistantTurnWithImages(config, conversationID, "Edited.", "", "chat-model", "ollama", "stop", []string{png}, "", run, ImageGenerateRequest{}); err != nil {
			t.Fatalf("appendChatAssistantTurnWithImages returned error: %v", err)
		}
	}
	appendVideo := func() {
		// Minimal MP4 "ftyp" box so the artifact reader's isVideoBytes sniff
		// accepts the file — same trick as the attachment tests.
		tmp := filepath.Join(t.TempDir(), "clip.mp4")
		mp4 := append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42\x00\x00\x00\x00"), []byte("video-body-bytes")...)
		if err := os.WriteFile(tmp, mp4, 0644); err != nil {
			t.Fatalf("WriteFile returned error: %v", err)
		}
		if _, err := appendChatAssistantTurnWithVideos(config, conversationID, "Animated.", "", "chat-model", "ollama", "stop", nil, ImageGenerateRequest{}, []ToolVideoFile{{TempPath: tmp, MimeType: "video/mp4"}}, VideoGenerateRequest{Model: "vid-model"}, run); err != nil {
			t.Fatalf("appendChatAssistantTurnWithVideos returned error: %v", err)
		}
	}
	if imageNewest {
		appendVideo()
		appendImage()
	} else {
		appendImage()
		appendVideo()
	}
	return storage, conversationID
}

// mediaArtifactIDByType walks a conversation newest-first and returns the
// most recent artifact ID of the given kind, for @-mention tests.
func mediaArtifactIDByType(t *testing.T, storage ConfigStorage, conversationID, kind string) string {
	t.Helper()
	detail, err := getConversation(storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	for i := len(detail.Turns) - 1; i >= 0; i-- {
		for _, content := range detail.Turns[i].Content {
			if content.Type == kind && content.ArtifactID != "" {
				return content.ArtifactID
			}
		}
	}
	t.Fatalf("no %s artifact in conversation %s", kind, conversationID)
	return ""
}

// TestResolveTurnMediaPureFollowUpBackfillsNewestKindOnly pins the fix for
// conv_150c5923a5c31be0cda40397: a bare "Animate the image" follow-up must
// not silently pick up one artifact of every kind — that pairing routes
// generate_video to motion control instead of image-to-video. With no
// explicit media, history backfills exactly one kind: whichever artifact is
// newest.
func TestResolveTurnMediaPureFollowUpBackfillsNewestKindOnly(t *testing.T) {
	cases := []struct {
		name        string
		imageNewest bool
		wantImages  int
		wantVideos  int
	}{
		{"image newest: animate-the-image stays image-to-video", true, 1, 0},
		{"video newest: extend-the-clip stays video-only", false, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storage, conversationID := writeConversationWithImageAndVideo(t, tc.imageNewest)
			req := ChatRequest{
				ConversationID: conversationID,
				Messages:       []ChatMessage{{Role: "user", Content: "Animate the image"}},
			}
			images, videos, _ := resolveTurnMedia(req, storage)
			if len(images) != tc.wantImages || len(videos) != tc.wantVideos {
				t.Fatalf("pure follow-up resolved %d image(s) / %d video(s), want %d/%d — history must backfill only the newest kind, never both", len(images), len(videos), tc.wantImages, tc.wantVideos)
			}
		})
	}
}

// TestResolveTurnMediaNeverPairsFallbackWithExplicit pins the second rule:
// the image+video combination selects motion control, so the other side must
// never arrive from the history walk when the user explicitly supplied only
// one of the two.
func TestResolveTurnMediaNeverPairsFallbackWithExplicit(t *testing.T) {
	// Video newest, so under the old per-kind walks the history video would
	// have ridden along with the attached image.
	storage, conversationID := writeConversationWithImageAndVideo(t, false)

	req := ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "Animate the image", Images: []string{"data:image/png;base64,QUJD"}},
		},
	}
	images, videos, _ := resolveTurnMedia(req, storage)
	if len(images) != 1 || len(videos) != 0 {
		t.Fatalf("attached-image turn resolved %d image(s) / %d video(s), want 1/0 — an uninvited history video must not flip the mode to motion control", len(images), len(videos))
	}

	req = ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "Extend the clip", Videos: []string{"data:video/mp4;base64,QUJD"}},
		},
	}
	images, videos, _ = resolveTurnMedia(req, storage)
	if len(images) != 0 || len(videos) != 1 {
		t.Fatalf("attached-video turn resolved %d image(s) / %d video(s), want 0/1 — an uninvited history image must not flip the mode to motion control", len(images), len(videos))
	}
}

// TestResolveTurnMediaMentionsStayPerKind pins the @-mention semantics across
// the refactor: mentioning one asset of one kind never pulls in artifacts of
// another kind, in either direction.
func TestResolveTurnMediaMentionsStayPerKind(t *testing.T) {
	storage, conversationID := writeConversationWithImageAndVideo(t, false)
	imageID := mediaArtifactIDByType(t, storage, conversationID, "image")
	videoID := mediaArtifactIDByType(t, storage, conversationID, "video")

	req := ChatRequest{
		ConversationID:     conversationID,
		ReferencedAssetIDs: []string{imageID},
		Messages:           []ChatMessage{{Role: "user", Content: "Animate @" + imageID}},
	}
	images, videos, _ := resolveTurnMedia(req, storage)
	if len(images) != 1 || len(videos) != 0 {
		t.Fatalf("image mention resolved %d image(s) / %d video(s), want 1/0", len(images), len(videos))
	}

	req.ReferencedAssetIDs = []string{videoID}
	images, videos, _ = resolveTurnMedia(req, storage)
	if len(images) != 0 || len(videos) != 1 {
		t.Fatalf("video mention resolved %d image(s) / %d video(s), want 0/1", len(images), len(videos))
	}
}

// TestResolveTurnMediaAudioBackfillsIndependently pins audio's exemption
// from the image/video gate: audio never flips the video mode, so the
// per-kind latest-wins fallback keeps serving transcribe_audio and lip-sync
// even when an image is explicit.
func TestResolveTurnMediaAudioBackfillsIndependently(t *testing.T) {
	storage, conversationID := writeConversationWithImageAndVideo(t, true)
	config := defaultAppConfig()
	config.Storage = storage
	tmp := filepath.Join(t.TempDir(), "clip.wav")
	// Minimal RIFF/WAVE header so the artifact reader's isAudioBytes sniff
	// accepts the file — same trick as the attachment tests.
	wav := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x00\x00\x00\x00"), 0x00)
	if err := os.WriteFile(tmp, wav, 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if _, err := appendChatAssistantTurnWithAudios(config, conversationID, "Narrated.", "", "chat-model", "ollama", "stop", []ToolAudioFile{{TempPath: tmp, MimeType: "audio/wav"}}, AudioGenerateRequest{}, fallbackHarnessRun("chat-model", "stop", 0)); err != nil {
		t.Fatalf("appendChatAssistantTurnWithAudios returned error: %v", err)
	}

	req := ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "Animate the image with this narration", Images: []string{"data:image/png;base64,QUJD"}},
		},
	}
	images, _, audios := resolveTurnMedia(req, storage)
	if len(images) != 1 {
		t.Fatalf("attached image = %d, want 1", len(images))
	}
	if len(audios) != 1 {
		t.Fatalf("history audio backfill = %d, want 1 — audio keeps its per-kind fallback alongside explicit images", len(audios))
	}
}

// writeConversationWithAssistantImage persists a conversation whose second
// turn is an assistant message carrying a model-generated PNG, returning the
// storage and conversationID for follow-up assertions. This mirrors how
// appendChatAssistantTurnWithImages writes a generated image onto an assistant
// turn in production, so the on-disk artifact shape is identical to a real
// image-generation turn. Used to verify the cross-turn fallback picks up
// generated images (which live on assistant turns), not just user-attached
// ones.
func writeConversationWithAssistantImage(t *testing.T) (ConfigStorage, string) {
	t.Helper()
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}
	pngDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(minimalPNG)
	conversationID, err := writeChatConversation(
		config,
		ChatRequest{
			Model: "chat-model",
			Messages: []ChatMessage{
				{Role: "user", Content: "Generate an image of a fox"},
			},
		},
		"Here is the image.",
		"",
		"chat-model",
		"ollama",
		"stop",
		4,
		"Image Test",
		fallbackHarnessRun("chat-model", "stop", 4),
	)
	if err != nil {
		t.Fatalf("writeChatConversation returned error: %v", err)
	}
	// Append a generated image onto an assistant turn, exactly as the harness
	// does after a successful generate_image tool call.
	if err := appendChatAssistantTurnWithImages(
		config, conversationID,
		"Here is the image of the fox you asked for.", "",
		"image-model", "ollama", "stop",
		[]string{pngDataURL}, "",
		fallbackHarnessRun("image-model", "stop", 4),
		ImageGenerateRequest{Model: "image-model", Prompt: "a fox"},
	); err != nil {
		t.Fatalf("appendChatAssistantTurnWithImages returned error: %v", err)
	}
	return storage, conversationID
}

// TestLatestAttachedImageIncludesAssistantTurn is the core regression test for
// reusing a generated image in a follow-up turn: with no current-turn
// attachment and an image on an assistant turn in history (the shape a
// generate_image turn produces), the fallback must return the re-hydrated data
// URL. Before broadening the walk to assistant turns, this returned "".
func TestLatestAttachedImageIncludesAssistantTurn(t *testing.T) {
	storage, conversationID := writeConversationWithAssistantImage(t)

	// No current-turn attachment — the fallback must walk history and find the
	// generated image on the assistant turn.
	req := ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "make a video of it"}, // no Images
		},
	}
	got := latestAttachedImagesForTurn(req, storage)
	if len(got) == 0 {
		t.Fatal("got empty, want the re-hydrated data URL for the assistant-turn (generated) image")
	}
	if !strings.HasPrefix(got[0], "data:image/png;base64,") {
		t.Errorf("got %q, want a png data URL", got[0])
	}
	// Round-trip: the re-hydrated bytes must match the generated image.
	decoded, _, err := decodeImagePayload(got[0])
	if err != nil {
		t.Fatalf("decodeImagePayload returned error: %v", err)
	}
	if !bytes.Equal(decoded, minimalPNG) {
		t.Errorf("re-hydrated image bytes do not match the generated minimalPNG")
	}
}

// TestLatestAttachedImageRecencyPrecedence confirms the newest image wins when
// both a user-attached and a generated image exist. Build history where a
// user-attached image is followed by a generated (assistant-turn) image: the
// generated image is newer, so it must shadow the user image. The walk is
// newest-first and role-agnostic.
func TestLatestAttachedImageRecencyPrecedence(t *testing.T) {
	root := t.TempDir()
	storage := ConfigStorage{
		Root:      filepath.Join(root, ".atelier"),
		History:   filepath.Join(root, ".atelier", "history"),
		Artifacts: filepath.Join(root, ".atelier", "history"),
	}
	config := defaultAppConfig()
	config.Storage = storage
	if err := ensureStorageDirs(storage); err != nil {
		t.Fatalf("ensureStorageDirs returned error: %v", err)
	}

	// Turn 1+2: a user-attached image (user turn) then an assistant text reply.
	// writeChatConversation writes both turns.
	userImageDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(minimalPNG)
	conversationID, err := writeChatConversation(
		config,
		ChatRequest{
			Model: "chat-model",
			Messages: []ChatMessage{
				{Role: "user", Content: "Here's my photo", Images: []string{userImageDataURL}},
			},
		},
		"Got it.",
		"",
		"chat-model", "ollama", "stop", 4, "Image Test",
		fallbackHarnessRun("chat-model", "stop", 4),
	)
	if err != nil {
		t.Fatalf("writeChatConversation returned error: %v", err)
	}

	// Turn 3: an assistant turn carrying a NEWER generated image. A distinct
	// byte sequence makes the two images distinguishable after re-hydration.
	generatedPNG := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x02, 0x08, 0x06, 0x00, 0x00, 0x00, 0xF4, 0x78, 0xD4, 0xFA,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4,
		0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82}
	if !isImageBytes(generatedPNG) {
		t.Fatalf("generatedPNG must look like an image to isImageBytes for this test to be meaningful")
	}
	generatedDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(generatedPNG)
	if err := appendChatAssistantTurnWithImages(
		config, conversationID,
		"Generated a new image.", "",
		"image-model", "ollama", "stop",
		[]string{generatedDataURL}, "",
		fallbackHarnessRun("image-model", "stop", 4),
		ImageGenerateRequest{Model: "image-model", Prompt: "something newer"},
	); err != nil {
		t.Fatalf("appendChatAssistantTurnWithImages returned error: %v", err)
	}

	// Follow-up turn with no attachment. The newest image (the generated one on
	// the assistant turn) must win over the older user-attached image.
	req := ChatRequest{
		ConversationID: conversationID,
		Messages: []ChatMessage{
			{Role: "user", Content: "make a video of it"},
		},
	}
	got := latestAttachedImagesForTurn(req, storage)
	if len(got) == 0 {
		t.Fatal("got empty, want the re-hydrated data URL")
	}
	// The returned data URL must decode to the generated (newer) PNG, not the
	// user-attached one.
	decoded, _, err := decodeImagePayload(got[0])
	if err != nil {
		t.Fatalf("decodeImagePayload returned error: %v", err)
	}
	if !bytes.Equal(decoded, generatedPNG) {
		t.Errorf("returned image does not match the newer generated image — recency precedence broken")
	}
}

func TestGenerateImageSendsAttachedImages(t *testing.T) {
	// The harness's attachment slots carry data URLs (fresh attachments are
	// normalized to that form; history fallback re-reads artifacts as data
	// URLs), while /api/generate wants bare base64 — so both shapes must land
	// on the wire stripped.
	bareOne := base64.StdEncoding.EncodeToString([]byte("source-one"))
	bareTwo := base64.StdEncoding.EncodeToString([]byte("source-two"))
	client := newOllamaClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/generate" {
				t.Fatalf("unexpected provider path %q", req.URL.Path)
			}
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("image request body is not JSON: %v", err)
			}
			images, ok := payload["images"].([]any)
			if !ok || len(images) != 2 || images[0] != bareOne || images[1] != bareTwo {
				t.Fatalf("image request images = %+v, want both sources as bare base64", payload["images"])
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(`{"model":"image-model","image":"iVBORw0KGgo=","done":true}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}),
	}, "http://ollama.test")

	if _, _, err := client.GenerateImage(t.Context(), ImageGenerateRequest{
		Model:  "image-model",
		Prompt: "Use these references",
		Images: []string{"data:image/png;base64," + bareOne, bareTwo},
	}); err != nil {
		t.Fatalf("GenerateImage returned error: %v", err)
	}
}

// TestGenerateImageToolTransformsAttachedImage verifies the generate_image tool
// switches to image-to-image when the turn has an attached image: it forwards
// the source frame as the request's image and selects the configured
// image-to-image model rather than the text-to-image default.
func TestGenerateImageToolTransformsAttachedImage(t *testing.T) {
	var captured ImageGenerateRequest
	tools := HarnessToolExecutionContext{
		Config:         AppConfig{Models: ConfigModels{ImageProvider: "fal"}},
		AttachedImages: []string{"data:image/png;base64,ABC"},
		GenerateImage: func(_ context.Context, req ImageGenerateRequest) (ollamaGenerateResponse, []byte, []string, error) {
			captured = req
			return ollamaGenerateResponse{Image: "data:image/png;base64,iVBORw0KGgo=", Done: true}, nil, nil, nil
		},
	}

	def := imageGenerationToolDefinition(tools.Config)
	result, summary, err := def.Execute(t.Context(), tools, HarnessToolCall{Content: "an impressionist painting of this"})
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if len(captured.Images) != 1 || captured.Images[0] != "data:image/png;base64,ABC" {
		t.Fatalf("captured images = %+v, want the attached source image forwarded", captured.Images)
	}
	if captured.Model != defaultFalImageEditModel {
		t.Errorf("model = %q, want image-to-image default %q", captured.Model, defaultFalImageEditModel)
	}
	if !strings.Contains(summary, "transformed the attached image") {
		t.Errorf("summary = %q, want it to mention transforming the attached image", summary)
	}
	if typed, ok := result.(ToolImageResult); !ok || typed.Count != 1 {
		t.Errorf("result = %+v, want a ToolImageResult with one image", result)
	}
}

// TestGenerateImageToolTextToImageWithoutAttachment verifies the text-to-image
// path is unchanged when no image is attached: no source image is forwarded and
// the text-to-image model is selected.
func TestGenerateImageToolTextToImageWithoutAttachment(t *testing.T) {
	var captured ImageGenerateRequest
	tools := HarnessToolExecutionContext{
		Config: AppConfig{Models: ConfigModels{ImageProvider: "fal"}},
		GenerateImage: func(_ context.Context, req ImageGenerateRequest) (ollamaGenerateResponse, []byte, []string, error) {
			captured = req
			return ollamaGenerateResponse{Image: "data:image/png;base64,iVBORw0KGgo=", Done: true}, nil, nil, nil
		},
	}

	def := imageGenerationToolDefinition(tools.Config)
	if _, _, err := def.Execute(t.Context(), tools, HarnessToolCall{Content: "a lighthouse at dusk"}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if len(captured.Images) != 0 {
		t.Errorf("captured images = %+v, want none for text-to-image", captured.Images)
	}
	if captured.Model != defaultFalImageModel {
		t.Errorf("model = %q, want text-to-image default %q", captured.Model, defaultFalImageModel)
	}
}

// TestGenerateImageToolResolutionTier pins the tier precedence in the
// generate_image Execute: an explicit resolution on the call wins and is marked
// explicit; without one the configured default tier applies unmarked; an
// unrecognized value falls back to the configured default. The tier drives both
// the derived pixels and the Resolution field the fal resolver forwards.
func TestGenerateImageToolResolutionTier(t *testing.T) {
	newTools := func(sizePreset string) (HarnessToolExecutionContext, *ImageGenerateRequest) {
		var captured ImageGenerateRequest
		tools := HarnessToolExecutionContext{
			Config: AppConfig{
				Models:     ConfigModels{ImageProvider: "fal"},
				Generation: ConfigGeneration{Image: ConfigImageGeneration{SizePreset: sizePreset, AspectRatio: "16:9"}},
			},
			GenerateImage: func(_ context.Context, req ImageGenerateRequest) (ollamaGenerateResponse, []byte, []string, error) {
				captured = req
				return ollamaGenerateResponse{Image: "data:image/png;base64,iVBORw0KGgo=", Done: true}, nil, nil, nil
			},
		}
		return tools, &captured
	}

	t.Run("explicit tier wins and is marked explicit", func(t *testing.T) {
		tools, captured := newTools("1k")
		def := imageGenerationToolDefinition(tools.Config)
		if _, _, err := def.Execute(t.Context(), tools, HarnessToolCall{Content: "a wallpaper", Resolution: "4k"}); err != nil {
			t.Fatalf("Execute returned error: %v", err)
		}
		if captured.Resolution != "4k" || !captured.ResolutionExplicit {
			t.Fatalf("resolution = %q (explicit %v), want explicit 4k over the 1k config", captured.Resolution, captured.ResolutionExplicit)
		}
		if captured.Width != 4096 {
			t.Errorf("width = %d, want the 4k long edge 4096", captured.Width)
		}
	})

	t.Run("omitted tier uses the configured default, unmarked", func(t *testing.T) {
		tools, captured := newTools("2k")
		def := imageGenerationToolDefinition(tools.Config)
		if _, _, err := def.Execute(t.Context(), tools, HarnessToolCall{Content: "a lighthouse"}); err != nil {
			t.Fatalf("Execute returned error: %v", err)
		}
		if captured.Resolution != "2k" || captured.ResolutionExplicit {
			t.Fatalf("resolution = %q (explicit %v), want the unmarked 2k default", captured.Resolution, captured.ResolutionExplicit)
		}
		if captured.Width != 2048 {
			t.Errorf("width = %d, want the 2k long edge 2048", captured.Width)
		}
	})

	t.Run("unrecognized tier falls back to the configured default", func(t *testing.T) {
		tools, captured := newTools("2k")
		def := imageGenerationToolDefinition(tools.Config)
		if _, _, err := def.Execute(t.Context(), tools, HarnessToolCall{Content: "a lighthouse", Resolution: "8k"}); err != nil {
			t.Fatalf("Execute returned error: %v", err)
		}
		if captured.Resolution != "2k" || captured.ResolutionExplicit {
			t.Fatalf("resolution = %q (explicit %v), want the 2k default for an unrecognized tier", captured.Resolution, captured.ResolutionExplicit)
		}
	})
}

// TestUpscaleImageToolRequiresAttachedImage verifies the tool errors when no
// source image is attached, since there is nothing to upscale.
func TestUpscaleImageToolRequiresAttachedImage(t *testing.T) {
	tools := HarnessToolExecutionContext{
		Config: AppConfig{Models: ConfigModels{ImageProvider: "fal"}},
		UpscaleImage: func(context.Context, ImageUpscaleRequest) (ollamaGenerateResponse, []string, error) {
			t.Fatal("UpscaleImage must not be called without an attached image")
			return ollamaGenerateResponse{}, nil, nil
		},
	}
	def := imageUpscaleToolDefinition(AppConfig{})
	_, _, err := def.Execute(t.Context(), tools, HarnessToolCall{Scale: "2x"})
	if err == nil || !strings.Contains(err.Error(), "attached image") {
		t.Fatalf("err = %v, want an error mentioning an attached image is required", err)
	}
}

// TestUpscaleImageToolDefaultsAndScaleMapping checks the default model, the
// 2x default, the 4x override, the forwarded source image, and the result shape.
func TestUpscaleImageToolDefaultsAndScaleMapping(t *testing.T) {
	tests := []struct {
		name       string
		scale      string
		wantScale  float64
		wantSuffix string
	}{
		{"default is 2x", "", 2.0, "2x with"},
		{"explicit 2x", "2x", 2.0, "2x with"},
		{"explicit 4x", "4x", 4.0, "4x with"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var captured ImageUpscaleRequest
			tools := HarnessToolExecutionContext{
				Config:         AppConfig{Models: ConfigModels{ImageProvider: "fal"}},
				AttachedImages: []string{"data:image/png;base64,ABC"},
				UpscaleImage: func(_ context.Context, req ImageUpscaleRequest) (ollamaGenerateResponse, []string, error) {
					captured = req
					return ollamaGenerateResponse{Image: "data:image/png;base64,iVBORw0KGgo=", Done: true}, nil, nil
				},
			}
			def := imageUpscaleToolDefinition(AppConfig{})
			result, summary, err := def.Execute(t.Context(), tools, HarnessToolCall{Scale: tc.scale})
			if err != nil {
				t.Fatalf("Execute returned error: %v", err)
			}
			if captured.Image != "data:image/png;base64,ABC" {
				t.Errorf("captured image = %q, want the attached source forwarded", captured.Image)
			}
			if captured.Model != defaultFalUpscaleModel {
				t.Errorf("model = %q, want upscale default %q", captured.Model, defaultFalUpscaleModel)
			}
			if captured.Scale != tc.wantScale {
				t.Errorf("scale = %v, want %v", captured.Scale, tc.wantScale)
			}
			if !strings.Contains(summary, tc.wantSuffix) {
				t.Errorf("summary = %q, want it to mention %q", summary, tc.wantSuffix)
			}
			if typed, ok := result.(ToolImageResult); !ok || typed.Count != 1 {
				t.Errorf("result = %+v, want a ToolImageResult with one image", result)
			}
		})
	}
}

// TestUpscaleImageToolHonorsModelOverride verifies a call-supplied model wins
// over the configured/default upscale model.
func TestUpscaleImageToolHonorsModelOverride(t *testing.T) {
	var captured ImageUpscaleRequest
	tools := HarnessToolExecutionContext{
		Config:         AppConfig{Models: ConfigModels{ImageProvider: "fal"}, Providers: ConfigProviders{Fal: ConfigFal{UpscaleModel: "fal-ai/clarity-upscaler"}}},
		AttachedImages: []string{"data:image/png;base64,ABC"},
		UpscaleImage: func(_ context.Context, req ImageUpscaleRequest) (ollamaGenerateResponse, []string, error) {
			captured = req
			return ollamaGenerateResponse{Image: "data:image/png;base64,iVBORw0KGgo=", Done: true}, nil, nil
		},
	}
	def := imageUpscaleToolDefinition(AppConfig{})
	if _, _, err := def.Execute(t.Context(), tools, HarnessToolCall{Model: "fal-ai/creative-upscaler"}); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if captured.Model != "fal-ai/creative-upscaler" {
		t.Errorf("model = %q, want the call override", captured.Model)
	}
}

// TestImageUpscaleConfiguredAndResolver covers the gating (provider-aware:
// replicate needs its token, every other provider needs a fal.ai key) and the
// resolver's configured→default fallback on both providers.
func TestImageUpscaleConfiguredAndResolver(t *testing.T) {
	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() {
		_ = clearFalAPIKey()
		_ = clearReplicateAPIKey()
		_ = clearRunwareAPIKey()
	})

	// With a key present the tool is offered on the fal-routed providers.
	if !imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "fal"}}) {
		t.Error("imageUpscaleConfigured(fal, with key) = false, want true")
	}
	if !imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "ollama"}}) {
		t.Error("imageUpscaleConfigured(ollama, with key) = false, want true")
	}
	// The replicate provider routes upscale to replicate — a fal key alone
	// must not light the tool up there.
	if imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "replicate"}}) {
		t.Error("imageUpscaleConfigured(replicate, only a fal key) = true, want false")
	}
	if err := saveReplicateAPIKey("replicate-test-key"); err != nil {
		t.Fatalf("saveReplicateAPIKey: %v", err)
	}
	if !imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "replicate"}}) {
		t.Error("imageUpscaleConfigured(replicate, with token) = false, want true")
	}

	// The runware provider routes upscale to runware — a fal key alone must
	// not light the tool up there.
	if imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "runware"}}) {
		t.Error("imageUpscaleConfigured(runware, only a fal key) = true, want false")
	}
	if err := saveRunwareAPIKey("runware-test-key"); err != nil {
		t.Fatalf("saveRunwareAPIKey: %v", err)
	}
	if !imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "runware"}}) {
		t.Error("imageUpscaleConfigured(runware, with key) = false, want true")
	}

	// With the key cleared the tool is not offered on the fal path.
	if err := clearFalAPIKey(); err != nil {
		t.Fatalf("clearFalAPIKey: %v", err)
	}
	if imageUpscaleConfigured(AppConfig{Models: ConfigModels{ImageProvider: "fal"}}) {
		t.Error("imageUpscaleConfigured(fal, no key) = true, want false")
	}

	if got := resolveDefaultImageUpscaleModel(AppConfig{}); got != defaultFalUpscaleModel {
		t.Errorf("resolveDefaultImageUpscaleModel(empty) = %q, want %q", got, defaultFalUpscaleModel)
	}
	if got := resolveDefaultImageUpscaleModel(AppConfig{Providers: ConfigProviders{Fal: ConfigFal{UpscaleModel: "fal-ai/clarity-upscaler"}}}); got != "fal-ai/clarity-upscaler" {
		t.Errorf("resolveDefaultImageUpscaleModel(configured) = %q, want fal-ai/clarity-upscaler", got)
	}
	// The replicate provider resolves its own slot and default.
	replicateConfig := AppConfig{Models: ConfigModels{ImageProvider: "replicate"}}
	if got := resolveDefaultImageUpscaleModel(replicateConfig); got != defaultReplicateUpscaleModel {
		t.Errorf("resolveDefaultImageUpscaleModel(replicate, unset) = %q, want %q", got, defaultReplicateUpscaleModel)
	}
	replicateConfig.Providers.Replicate.UpscaleModel = "philz1337x/clarity-upscaler"
	if got := resolveDefaultImageUpscaleModel(replicateConfig); got != "philz1337x/clarity-upscaler" {
		t.Errorf("resolveDefaultImageUpscaleModel(replicate, configured) = %q", got)
	}
	// The runware provider resolves its own slot and default.
	runwareConfig := AppConfig{Models: ConfigModels{ImageProvider: "runware"}}
	if got := resolveDefaultImageUpscaleModel(runwareConfig); got != defaultRunwareImageUpscaleModel {
		t.Errorf("resolveDefaultImageUpscaleModel(runware, unset) = %q, want %q", got, defaultRunwareImageUpscaleModel)
	}
	runwareConfig.Providers.Runware.UpscaleModel = "runware:500@1"
	if got := resolveDefaultImageUpscaleModel(runwareConfig); got != "runware:500@1" {
		t.Errorf("resolveDefaultImageUpscaleModel(runware, configured) = %q", got)
	}
}

// TestIsFalUpscaleModel covers the id/tag filter that narrows fal's broad
// image-to-image category down to upscalers. fal tags inconsistently, so the
// id is the reliable signal — both must be checked.
func TestIsFalUpscaleModel(t *testing.T) {
	cases := []struct {
		name  string
		model FalModel
		want  bool
	}{
		{"id with upscaling", FalModel{ID: "fal-ai/clarity-upscaler"}, true},
		{"id with upscale", FalModel{ID: "fal-ai/seedvr/upscale/image"}, true},
		{"tag upscaling", FalModel{ID: "fal-ai/esrgan", Tags: []string{"upscaling", "high-res"}}, true},
		{"tag upscale", FalModel{ID: "fal-ai/x", Tags: []string{"upscale", "image-to-image"}}, true},
		{"non-upscale image edit", FalModel{ID: "fal-ai/flux/dev/image-to-image", Tags: []string{"image-editing"}}, false},
		{"background removal", FalModel{ID: "fal-ai/birefnet/v2", Tags: []string{"background removal", "segmentation"}}, false},
		{"inpainting", FalModel{ID: "fal-ai/some-inpainter", Tags: []string{"inpainting"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFalUpscaleModel(tc.model); got != tc.want {
				t.Errorf("isFalUpscaleModel(%+v) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestIsFalVideoExtendModel covers the id/tag filter that narrows fal's broad
// video-to-video category down to video-extend endpoints. Entries below are
// lifted from the live catalog — including several that only escaped the
// category's tail once ListModels stopped truncating at 200 (magi, ltx-13b,
// ltx-v097) — plus the "continue" naming MiniMax's H3 continuation endpoints
// use. It must leave the category's other partitions (motion, lipsync) alone —
// the three filters partition the category.
func TestIsFalVideoExtendModel(t *testing.T) {
	cases := []struct {
		name  string
		model FalModel
		want  bool
	}{
		{"veo extend by id", FalModel{ID: "fal-ai/veo3.1/extend-video", Tags: []string{"extend-video"}}, true},
		{"veo fast extend by id", FalModel{ID: "fal-ai/veo3.1/fast/extend-video"}, true},
		{"ltx extend by id", FalModel{ID: "fal-ai/ltx-2.3/extend-video", Tags: []string{"stylized", "transform", "lipsync"}}, true},
		{"pixverse extend by tag", FalModel{ID: "fal-ai/pixverse/v6/extend", Tags: []string{"video-to-video", "extend"}}, true},
		{"grok extend by id", FalModel{ID: "xai/grok-imagine-video/extend-video", Tags: []string{"video-edit", "v2v"}}, true},
		{"magi extend-video", FalModel{ID: "fal-ai/magi/extend-video"}, true},
		{"ltx 13b extend", FalModel{ID: "fal-ai/ltx-video-13b-dev/extend"}, true},
		{"ltx v097 extend", FalModel{ID: "fal-ai/ltx-video-v097/extend"}, true},
		{"lora extend tail", FalModel{ID: "fal-ai/ltx-2-19b/extend-video/lora"}, true},
		{"minimax continue by id", FalModel{ID: "minimax/h3/continue-video"}, true},
		{"continue by tag", FalModel{ID: "acme/video-edit", Tags: []string{"continue", "video-to-video"}}, true},
		{"motion-control endpoint", FalModel{ID: "fal-ai/kling-video/v2.6/pro/motion-control"}, false},
		{"lipsync endpoint", FalModel{ID: "fal-ai/sync-lipsync/v2/pro", Tags: []string{"lipsync"}}, false},
		{"minimax reference-to-video", FalModel{ID: "minimax/h3/reference-to-video", Tags: []string{"stylized", "transform", "lipsync"}}, false},
		{"plain text-to-video", FalModel{ID: "fal-ai/kling-video/v2/master/text-to-video"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFalVideoExtendModel(tc.model); got != tc.want {
				t.Errorf("isFalVideoExtendModel(%+v) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestIsFalVideoMotionModel covers the id/tag filter that narrows fal's broad
// video-to-video category down to motion-control endpoints. It must match the
// Kling motion-control ids while leaving the category's other partitions
// (extend, lipsync) alone — the three filters partition the category.
func TestIsFalVideoMotionModel(t *testing.T) {
	cases := []struct {
		name  string
		model FalModel
		want  bool
	}{
		{"kling v2.6 motion-control", FalModel{ID: "fal-ai/kling-video/v2.6/pro/motion-control", Tags: []string{"video-to-video"}}, true},
		{"motion by id", FalModel{ID: "acme/motion-transfer"}, true},
		{"motion by tag", FalModel{ID: "acme/video-edit", Tags: []string{"motion", "video-to-video"}}, true},
		{"extend endpoint", FalModel{ID: "fal-ai/veo3.1/extend-video", Tags: []string{"extend"}}, false},
		{"lipsync endpoint", FalModel{ID: "fal-ai/sync-lipsync/v2/pro", Tags: []string{"lipsync"}}, false},
		{"plain text-to-video", FalModel{ID: "fal-ai/kling-video/v2/master/text-to-video"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFalVideoMotionModel(tc.model); got != tc.want {
				t.Errorf("isFalVideoMotionModel(%+v) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestIsFalLipsyncModel covers the id/tag filter that narrows fal's categories
// down to lip-sync endpoints. Entries below are lifted from the live catalog:
// fal tags lipsync inconsistently, and Kling's ai-avatar endpoints carry no tag
// at all (they sit in image-to-video despite being audio-driven talking heads),
// so the id check carries them. Avatar matching is Kling-scoped — other avatar
// endpoints (argil's avatar-id input, fal-ai/ai-avatar text variants) don't take
// an audio+image pair and must stay false.
func TestIsFalLipsyncModel(t *testing.T) {
	cases := []struct {
		name  string
		model FalModel
		want  bool
	}{
		{"kling ai-avatar v2 standard", FalModel{ID: "fal-ai/kling-video/ai-avatar/v2/standard"}, true},
		{"kling ai-avatar v2 pro", FalModel{ID: "fal-ai/kling-video/ai-avatar/v2/pro"}, true},
		{"kling v1 standard ai-avatar", FalModel{ID: "fal-ai/kling-video/v1/standard/ai-avatar"}, true},
		{"kling v1 pro ai-avatar", FalModel{ID: "fal-ai/kling-video/v1/pro/ai-avatar"}, true},
		{"sync-lipsync by id", FalModel{ID: "fal-ai/sync-lipsync/v2/pro"}, true},
		{"kling lipsync audio-to-video by id", FalModel{ID: "fal-ai/kling-video/lipsync/audio-to-video", Tags: []string{"audio to video", "lipsync"}}, true},
		{"kling lipsync text-to-video by id", FalModel{ID: "fal-ai/kling-video/lipsync/text-to-video", Tags: []string{"text to video", "lipsync"}}, true},
		{"lipsync by tag", FalModel{ID: "fal-ai/latentsync", Tags: []string{"lipsync", "video-to-video"}}, true},
		{"lip sync tag with space", FalModel{ID: "fal-ai/veed/lip-sync", Tags: []string{"lip sync"}}, true},
		{"kling plain image-to-video", FalModel{ID: "fal-ai/kling-video/v2/master/image-to-video"}, false},
		{"argil avatar id input", FalModel{ID: "argil/avatars/audio-to-video"}, false},
		{"fal text-driven avatar", FalModel{ID: "fal-ai/ai-avatar/single-text"}, false},
		{"heygen avatar4", FalModel{ID: "fal-ai/heygen/avatar4/image-to-video"}, false},
		{"plain text-to-video", FalModel{ID: "fal-ai/kling-video/v2/master/text-to-video"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFalLipsyncModel(tc.model); got != tc.want {
				t.Errorf("isFalLipsyncModel(%+v) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestFalTextDrivenLipsyncModel covers the picker-side exclusion layered on
// isFalLipsyncModel: fal's text-driven lipsync variants (kling's
// lipsync/text-to-video takes TTS text, no audio_url) cannot serve lip_sync's
// required audio clip, so the video+audio picker must never list them. The
// audio-driven siblings — including kling's lipsync/audio-to-video, which fal
// also files under text-to-video — stay listable.
func TestFalTextDrivenLipsyncModel(t *testing.T) {
	cases := []struct {
		name  string
		model FalModel
		want  bool
	}{
		{"kling text-to-video lipsync by tag", FalModel{ID: "fal-ai/kling-video/lipsync/text-to-video", Tags: []string{"text to video", "lipsync"}}, true},
		{"kling text-to-video lipsync by id alone", FalModel{ID: "fal-ai/kling-video/lipsync/text-to-video"}, true},
		{"text-driven tag on any id", FalModel{ID: "fal-ai/some-lipsync", Tags: []string{"text to video"}}, true},
		{"kling audio-to-video lipsync", FalModel{ID: "fal-ai/kling-video/lipsync/audio-to-video", Tags: []string{"audio to video", "lipsync"}}, false},
		{"sync-lipsync v2", FalModel{ID: "fal-ai/sync-lipsync/v2", Tags: []string{"animation", "lip sync"}}, false},
		{"audio-to-video tag is not text-driven", FalModel{ID: "veed/avatars/audio-to-video", Tags: []string{"lipsync", "audio-to-video"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := falTextDrivenLipsyncModel(tc.model); got != tc.want {
				t.Errorf("falTextDrivenLipsyncModel(%+v) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestResolveDefaultVideoMotionModel mirrors the upscale resolver test: an unset
// VideoMotionModel falls back to the Kling motion-control default; a configured
// value wins.
func TestResolveDefaultVideoMotionModel(t *testing.T) {
	if got := resolveDefaultVideoMotionModel(AppConfig{}); got != defaultFalVideoMotionModel {
		t.Errorf("resolveDefaultVideoMotionModel(empty) = %q, want %q", got, defaultFalVideoMotionModel)
	}
	if got := resolveDefaultVideoMotionModel(AppConfig{Providers: ConfigProviders{Fal: ConfigFal{VideoMotionModel: "acme/motion-control"}}}); got != "acme/motion-control" {
		t.Errorf("resolveDefaultVideoMotionModel(configured) = %q, want acme/motion-control", got)
	}
}

func TestResolveDefaultVideoKeyframeModel(t *testing.T) {
	if got := resolveDefaultVideoKeyframeModel(AppConfig{}); got != defaultFalVideoKeyframeModel {
		t.Errorf("resolveDefaultVideoKeyframeModel(empty) = %q, want %q", got, defaultFalVideoKeyframeModel)
	}
	cfg := AppConfig{}
	cfg.Providers.Fal.VideoKeyframeModel = "fal-ai/custom/keyframe"
	if got := resolveDefaultVideoKeyframeModel(cfg); got != "fal-ai/custom/keyframe" {
		t.Errorf("resolveDefaultVideoKeyframeModel(configured) = %q, want the configured value", got)
	}
	// On runware the pinned image-to-video model serves the transition — the
	// same packaging declares t2v, i2v, and the two-frame inputs.frameImages —
	// so the fal keyframe slot is ignored and the runware i2v slot (with its
	// Kling 4.0 default) decides.
	runware := AppConfig{}
	runware.Models.VideoProvider = "runware"
	if got := resolveDefaultVideoKeyframeModel(runware); got != defaultRunwareVideoImageModel {
		t.Errorf("resolveDefaultVideoKeyframeModel(runware empty) = %q, want %q", got, defaultRunwareVideoImageModel)
	}
	runware.Providers.Fal.VideoKeyframeModel = "fal-ai/custom/keyframe"
	runware.Providers.Runware.VideoImageModel = "klingai:custom@4.0"
	if got := resolveDefaultVideoKeyframeModel(runware); got != "klingai:custom@4.0" {
		t.Errorf("resolveDefaultVideoKeyframeModel(runware configured) = %q, want the runware image-to-video slot", got)
	}
}

// TestIsFalSpeechModel covers the id/tag filter that separates speech endpoints
// from fal's broad text-to-audio category. Entries below are lifted from the
// live catalog: fal files elevenlabs/tts, kokoro, zonos, and friends under
// text-to-audio (not text-to-speech), most with no speech tag at all, so the
// id is the reliable signal — both must be checked. Music/sfx entries that
// carry near-miss tags (lipsync on minimax-music) must stay false.
func TestIsFalSpeechModel(t *testing.T) {
	cases := []struct {
		name  string
		model FalModel
		want  bool
	}{
		{"elevenlabs tts by id", FalModel{ID: "fal-ai/elevenlabs/tts/multilingual-v2", Tags: []string{"audio"}}, true},
		{"elevenlabs tts v3 by id", FalModel{ID: "fal-ai/elevenlabs/tts/eleven-v3", Tags: []string{"audio"}}, true},
		{"text-to-dialogue by id", FalModel{ID: "fal-ai/elevenlabs/text-to-dialogue/eleven-v3", Tags: []string{"audio"}}, true},
		{"gemini tts by id", FalModel{ID: "fal-ai/gemini-tts", Tags: []string{"text-to-speech", "audio"}}, true},
		{"f5 tts by id and tag", FalModel{ID: "fal-ai/f5-tts", Tags: []string{"speech"}}, true},
		{"kokoro by tag only", FalModel{ID: "fal-ai/kokoro/american-english", Tags: []string{"speech"}}, true},
		{"csm by tag only", FalModel{ID: "fal-ai/csm-1b", Tags: []string{"conversational", "text to speech"}}, true},
		{"zonos voice cloning by tag", FalModel{ID: "fal-ai/zonos", Tags: []string{"voice cloning"}}, true},
		{"sound effects v2", FalModel{ID: "fal-ai/elevenlabs/sound-effects/v2", Tags: []string{"sound"}}, false},
		{"elevenlabs music", FalModel{ID: "fal-ai/elevenlabs/music", Tags: []string{"music", "text-to-music"}}, false},
		{"minimax music with lipsync tag", FalModel{ID: "fal-ai/minimax-music/v2.6", Tags: []string{"stylized", "transform", "lipsync"}}, false},
		{"stable audio text-to-audio", FalModel{ID: "fal-ai/stable-audio-25/text-to-audio", Tags: []string{"audio"}}, false},
		{"sonilo sound effects", FalModel{ID: "sonilo/v1.1/text-to-sound-effects", Tags: []string{"sfx", "audio", "effects"}}, false},
		{"lyria sfx", FalModel{ID: "fal-ai/lyria3/pro", Tags: []string{"audio", "sfx"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFalSpeechModel(tc.model); got != tc.want {
				t.Errorf("isFalSpeechModel(%+v) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestResolveDefaultImageEditModel mirrors TestImageUpscaleConfiguredAndResolver:
// when the image provider is fal and ImageEditModel is unset, the resolver falls
// back to defaultFalImageEditModel; when set, it returns the configured value.
// For a non-fal provider the resolver defers to the Ollama image model (Ollama
// reuses its single image model for image-to-image). The runware provider
// resolves its own slot with a generation-slot fallback: a config from the
// single-slot era (or a conversation pin saved before the split, which landed
// on Model) keeps editing with the model it always did.
func TestResolveDefaultImageEditModel(t *testing.T) {
	// Empty config (no fal provider) → Ollama image model, which is empty here.
	if got := resolveDefaultImageEditModel(AppConfig{}); got != "" {
		t.Errorf("resolveDefaultImageEditModel(empty) = %q, want empty (Ollama image model)", got)
	}
	// fal provider, no ImageEditModel set → hardcoded default.
	if got := resolveDefaultImageEditModel(AppConfig{Models: ConfigModels{ImageProvider: "fal"}}); got != defaultFalImageEditModel {
		t.Errorf("resolveDefaultImageEditModel(fal, unset) = %q, want %q", got, defaultFalImageEditModel)
	}
	// fal provider with an explicit ImageEditModel → that value wins.
	want := "fal-ai/nano-banana-pro"
	if got := resolveDefaultImageEditModel(AppConfig{
		Models:    ConfigModels{ImageProvider: "fal"},
		Providers: ConfigProviders{Fal: ConfigFal{ImageEditModel: want}},
	}); got != want {
		t.Errorf("resolveDefaultImageEditModel(configured) = %q, want %q", got, want)
	}
	// Non-fal provider → Ollama image model wins, ImageEditModel is ignored.
	if got := resolveDefaultImageEditModel(AppConfig{
		Models:    ConfigModels{ImageProvider: "ollama"},
		Providers: ConfigProviders{Ollama: ConfigOllama{Models: ConfigOllamaModels{Image: "x/s-image:latest"}}},
	}); got != "x/s-image:latest" {
		t.Errorf("resolveDefaultImageEditModel(ollama) = %q, want Ollama image model", got)
	}
	// runware provider, no slot set → the image-to-image default.
	if got := resolveDefaultImageEditModel(AppConfig{Models: ConfigModels{ImageProvider: "runware"}}); got != defaultRunwareImageEditModel {
		t.Errorf("resolveDefaultImageEditModel(runware, unset) = %q, want %q", got, defaultRunwareImageEditModel)
	}
	// runware provider with an explicit ImageEditModel → that value wins.
	runwareConfig := AppConfig{
		Models:    ConfigModels{ImageProvider: "runware"},
		Providers: ConfigProviders{Runware: ConfigRunware{ImageEditModel: "google:4@2"}},
	}
	if got := resolveDefaultImageEditModel(runwareConfig); got != "google:4@2" {
		t.Errorf("resolveDefaultImageEditModel(runware, configured) = %q, want google:4@2", got)
	}
	// runware provider from the single-slot era: ImageEditModel unset but the
	// generation slot populated → the generation slot serves edits.
	legacyConfig := AppConfig{
		Models:    ConfigModels{ImageProvider: "runware"},
		Providers: ConfigProviders{Runware: ConfigRunware{Model: "runware:106@1"}},
	}
	if got := resolveDefaultImageEditModel(legacyConfig); got != "runware:106@1" {
		t.Errorf("resolveDefaultImageEditModel(runware, legacy Model only) = %q, want the generation slot", got)
	}
}

// TestMergeAppConfigSeedsRunwareImageEditModel pins the runware image-to-image
// seed: pinning runware as the image provider seeds the edit slot the
// provider-selection way, so a single-slot-era config (Model persisted, edit
// slot empty) edits with Kontext [dev] even after its Model moves to a pure
// generation model. An explicit edit slot always wins, and a non-runware
// provider gains nothing.
func TestMergeAppConfigSeedsRunwareImageEditModel(t *testing.T) {
	legacy := defaultAppConfig()
	legacy.Models.ImageProvider = "runware"
	legacy.Providers.Runware.Model = "runware:106@1"
	legacy.Providers.Runware.ImageEditModel = ""
	merged := mergeAppConfig(legacy)
	if merged.Providers.Runware.ImageEditModel != defaultRunwareImageEditModel {
		t.Fatalf("merged imageEditModel = %q, want the default %q", merged.Providers.Runware.ImageEditModel, defaultRunwareImageEditModel)
	}
	if merged.Providers.Runware.Model != "runware:106@1" {
		t.Fatalf("merge must not touch model, got %q", merged.Providers.Runware.Model)
	}

	fresh := defaultAppConfig()
	fresh.Models.ImageProvider = "runware"
	fresh.Providers.Runware.Model = ""
	fresh.Providers.Runware.ImageEditModel = ""
	merged = mergeAppConfig(fresh)
	if merged.Providers.Runware.Model != defaultRunwareImageModel || merged.Providers.Runware.ImageEditModel != defaultRunwareImageEditModel {
		t.Fatalf("fresh runware config seeded model=%q edit=%q", merged.Providers.Runware.Model, merged.Providers.Runware.ImageEditModel)
	}

	explicit := defaultAppConfig()
	explicit.Models.ImageProvider = "runware"
	explicit.Providers.Runware.ImageEditModel = "google:4@3"
	if merged := mergeAppConfig(explicit); merged.Providers.Runware.ImageEditModel != "google:4@3" {
		t.Fatalf("explicit imageEditModel must win, got %q", merged.Providers.Runware.ImageEditModel)
	}

	other := defaultAppConfig()
	other.Models.ImageProvider = "fal"
	other.Providers.Runware.ImageEditModel = ""
	if merged := mergeAppConfig(other); merged.Providers.Runware.ImageEditModel != "" {
		t.Fatalf("fal-pinned config should gain no runware imageEditModel, got %q", merged.Providers.Runware.ImageEditModel)
	}
}

// TestRunwareImageEditModelsFilter pins the edit picker's all-tags filter: the
// index tags the prompt-driven editors image-to-image + edit, while the
// same-tagged utility family — upscalers, background removers, ControlNet
// preprocessors, mask models, and plain i2i re-rollers — carries
// image-to-image without edit. Entries shaped like the live index.
func TestRunwareImageEditModelsFilter(t *testing.T) {
	cases := []struct {
		name string
		id   string
		tags []string
		want bool
	}{
		{"kontext dev", "runware:106@1", []string{"image-to-image", "edit", "checkpoint"}, true},
		{"nano banana 2", "google:4@3", []string{"text-to-image", "image-to-image", "edit", "checkpoint"}, true},
		{"seedream 4.0", "bytedance:5@0", []string{"text-to-image", "image-to-image", "edit", "checkpoint"}, true},
		{"qwen edit", "runware:108@20", []string{"image-to-image", "edit", "checkpoint"}, true},
		{"upscaler", "runware:504@1", []string{"image-to-image", "upscale", "checkpoint"}, false},
		{"background remover", "runware:112@5", []string{"image-to-image", "remove-background", "checkpoint"}, false},
		{"preprocessor", "runware:controlnet-preprocess@canny", []string{"image-to-image", "preprocess", "edge-detection", "checkpoint"}, false},
		{"mask model", "runware:35@8", []string{"image-to-image", "mask", "checkpoint"}, false},
		{"plain i2i", "runware:101@1", []string{"text-to-image", "checkpoint"}, false},
		{"inpaint fill", "bfl:1@2", []string{"image-to-image", "checkpoint"}, false},
	}
	for _, tc := range cases {
		if got := runwareModelHasAllCapabilities(RunwareModel{ID: tc.id, Capabilities: tc.tags}, []string{"edit", "image-to-image"}); got != tc.want {
			t.Errorf("%s (%s): serves = %v, want %v", tc.name, tc.id, got, tc.want)
		}
	}
}

// TestListFalImageEditModelsFilter verifies the non-upscale filter that
// ListFalImageEditModels applies to fal's broad image-to-image category — the
// inverse of ListFalUpscaleModels. Both listers share falImageUpscalingCategory
// and the isFalUpscaleModel predicate; this test pins the inverse selection so
// the picker shows flux/dev/image-to-image, background removal, inpainting, etc.
// without the upscalers. The full HTTP path is exercised via ListModels in
// fal_client_test.go; here we cover the App-level selection.
func TestListFalImageEditModelsFilter(t *testing.T) {
	catalog := []FalModel{
		{ID: "fal-ai/flux/dev/image-to-image", Tags: []string{"image-editing"}},
		{ID: "fal-ai/clarity-upscaler"},
		{ID: "fal-ai/birefnet/v2", Tags: []string{"background removal"}},
		{ID: "fal-ai/esrgan", Tags: []string{"upscaling"}},
		{ID: "fal-ai/some-inpainter", Tags: []string{"inpainting"}},
	}
	var got []string
	for _, m := range catalog {
		if !isFalUpscaleModel(m) {
			got = append(got, m.ID)
		}
	}
	want := []string{"fal-ai/flux/dev/image-to-image", "fal-ai/birefnet/v2", "fal-ai/some-inpainter"}
	if len(got) != len(want) {
		t.Fatalf("filtered ids = %v, want %v (upscalers excluded)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("filtered ids[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestDecodeTriageDecisionAcceptsBareAndFencedJSON(t *testing.T) {
	decision, err := decodeTriageDecision("```json\n{\"needsTools\":true,\"responseMode\":\"text\",\"toolTask\":\"Read status.txt\",\"reason\":\"workspace question\"}\n```")
	if err != nil || !decision.NeedsTools || decision.ResponseMode != "text" || decision.ToolTask != "Read status.txt" {
		t.Fatalf("decision = %+v, err = %v, want fenced JSON accepted", decision, err)
	}
	decision, err = decodeTriageDecision(`{"needsTools":false,"responseMode":"text","toolTask":"","reason":"general knowledge"}`)
	if err != nil || decision.NeedsTools || decision.ResponseMode != "text" || decision.Reason != "general knowledge" {
		t.Fatalf("decision = %+v, err = %v, want bare JSON accepted", decision, err)
	}
	if _, err = decodeTriageDecision("I think tools are needed."); err == nil {
		t.Fatal("prose triage response must be rejected")
	}
}

func TestTriageSystemPromptListsToolsSkillsAndRoot(t *testing.T) {
	registry := filesystemToolRegistry()
	prompt := triageSystemPrompt(registry, []SkillIndexEntry{{Name: "cleanup", Description: "Tidy the workspace"}}, "/tmp/workspace", false)
	for _, want := range []string{"read_file", "run_command", "cleanup: Tidy the workspace", "/tmp/workspace", "needsTools", "responseMode"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("triage prompt missing %q:\n%s", want, prompt)
		}
	}
	if prompt2 := triageSystemPrompt(registry, nil, "/tmp/workspace", false); !strings.Contains(prompt2, "(none)") {
		t.Fatalf("triage prompt without skills should list (none):\n%s", prompt2)
	}
}

func TestTriageChatTurnParsesDecision(t *testing.T) {
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(data, &payload)
		if payload["model"] != "chat-box-model" {
			t.Fatalf("triage model = %v, want chat-box-model", payload["model"])
		}
		if payload["format"] == nil {
			t.Fatal("triage request missing structured output format")
		}
		decision := `{"needsTools":true,"responseMode":"text","toolTask":"Read status.txt","reason":"workspace question"}`
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, completion, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "What is the project status?"}},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
	if !decision.NeedsTools || decision.ResponseMode != "text" || decision.ToolTask != "Read status.txt" || decision.Error != "" {
		t.Fatalf("decision = %+v, want parsed tool request with responseMode text", decision)
	}
	if completion.EvalTokens != 2 {
		t.Fatalf("completion tokens = %d, want telemetry from provider", completion.EvalTokens)
	}
}

func TestTriageChatTurnFailsSafeToToolPath(t *testing.T) {
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("boom")), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "anything"}},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
	if !decision.NeedsTools {
		t.Fatal("triage failure must fail safe to the tool path (planner can still decline tools)")
	}
	if decision.Error == "" {
		t.Fatal("triage failure must record the error for telemetry")
	}
}

func TestTriageChatTurnStripsImagesFromRequest(t *testing.T) {
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(data, &payload)
		messages, _ := payload["messages"].([]any)
		for _, m := range messages {
			msg, _ := m.(map[string]any)
			if images, ok := msg["images"]; ok && images != nil {
				if imgs, ok := images.([]any); ok && len(imgs) > 0 {
					t.Fatalf("triage request must not include images, got: %v", images)
				}
			}
			// Audio bytes must be stripped for the same reason as images: the
			// routing model doesn't need them and would otherwise carry dead weight.
			if audios, ok := msg["audios"]; ok && audios != nil {
				if arr, ok := audios.([]any); ok && len(arr) > 0 {
					t.Fatalf("triage request must not include audios, got: %v", audios)
				}
			}
		}
		decision := `{"needsTools":false,"responseMode":"vision","toolTask":"","reason":"general knowledge"}`
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":1}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL: "http://ollama.test",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "describe this",
			Images:  []string{"data:image/png;base64,AAAA"},
			Audios:  []string{"data:audio/wav;base64,UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YQAAAAA="},
		}},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
	if decision.Error != "" {
		t.Fatalf("decision = %+v, want clean decision with media stripped", decision)
	}
}

// TestAvailableMediaNoteCountsBeyondAttachments verifies the second bracketed
// note counts only media the latest user message did NOT explicitly attach:
// @-mentioned assets and the resolveTurnMedia history fallback. Slots fully
// explained by the message's own attachments must render no note, so an
// ordinary attached-media turn is unchanged.
func TestAvailableMediaNoteCountsBeyondAttachments(t *testing.T) {
	extendFollowUp := []ChatMessage{{Role: "user", Content: "Extend this video."}}
	attachedVideo := []ChatMessage{{Role: "user", Content: "Extend this clip.", Videos: []string{"v1"}}}
	attachedImages := []ChatMessage{{Role: "user", Content: "Animate these.", Images: []string{"data:image/png;base64,aTE=", "data:image/png;base64,aTI="}}}
	cases := []struct {
		name     string
		slots    turnMediaSlots
		messages []ChatMessage
		want     string
	}{
		{"history video grounds bare follow-up", turnMediaSlots{videos: []string{"v1"}}, extendFollowUp, "[Available media: 1 video]"},
		{"image and audio mention/fallback mix", turnMediaSlots{images: []string{"data:image/png;base64,aTE="}, audios: []string{"a1"}}, extendFollowUp, "[Available media: 1 image, 1 audio clip]"},
		{"attachment explains the slot — no note", turnMediaSlots{videos: []string{"v1"}}, attachedVideo, ""},
		{"mention beyond attachments counted", turnMediaSlots{images: []string{"data:image/png;base64,aTE=", "data:image/png;base64,aTI=", "data:image/png;base64,aTM="}}, attachedImages, "[Available media: 1 image]"},
		{"no resolved media — no note", turnMediaSlots{}, extendFollowUp, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := availableMediaNote(tc.slots, tc.messages); got != tc.want {
				t.Fatalf("availableMediaNote = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMessagesWithAttachmentNotesStacksAvailableMedia pins how the two notes
// compose on the latest user message: the attachment note stays first (the
// system prompt's "begins with [Attachments: ...]" contract), the
// available-media note follows, and the original text survives after both.
// Historical messages stay untouched.
func TestMessagesWithAttachmentNotesStacksAvailableMedia(t *testing.T) {
	messages := []ChatMessage{
		{Role: "user", Content: "Create video: the character reads on the couch."},
		{Role: "assistant", Content: "The video has been generated based on your request."},
		{Role: "user", Content: "Extend this video: earthquake rumble.", Images: []string{"data:image/png;base64,aTE="}},
	}
	result := messagesWithAttachmentNotes(messages, turnMediaSlots{
		images: []string{"data:image/png;base64,aTE=", "data:image/png;base64,aTI="}, // first attached, second mentioned
		videos: []string{"v1"},                                                       // history fallback
	}, "")
	latest := result[2]
	if !strings.HasPrefix(latest.Content, "[Attachments: 1 image]\n[Available media: 1 image, 1 video]\n") {
		t.Fatalf("latest user content = %q, want attachment note first, then available-media note", latest.Content)
	}
	if !strings.HasSuffix(latest.Content, "Extend this video: earthquake rumble.") {
		t.Fatalf("latest user content = %q, original text must survive after the notes", latest.Content)
	}
	if result[1].Content != "The video has been generated based on your request." {
		t.Fatalf("assistant history = %q, must be untouched", result[1].Content)
	}

	// An @-mentioned comic's note joins the block LAST — nearest the user's
	// own words — and only when the turn mentions one.
	withComic := messagesWithAttachmentNotes(messages, turnMediaSlots{
		images: []string{"data:image/png;base64,aTE=", "data:image/png;base64,aTI="},
		videos: []string{"v1"},
	}, "[Referenced comic: @cbc_0aa11bb2 names a saved comic]")
	if want := "[Attachments: 1 image]\n[Available media: 1 image, 1 video]\n[Referenced comic: @cbc_0aa11bb2 names a saved comic]\n"; !strings.HasPrefix(withComic[2].Content, want) {
		t.Fatalf("latest user content = %q, want the comic note after the media notes", withComic[2].Content)
	}
	withoutComic := messagesWithAttachmentNotes(messages, turnMediaSlots{}, "[Referenced comic: x]")
	if !strings.HasPrefix(withoutComic[2].Content, "[Attachments: 1 image]\n[Referenced comic: x]\n") {
		t.Fatalf("latest user content = %q, want the comic note to ride without the media notes too", withoutComic[2].Content)
	}
}

// TestAttachmentNoteBuildsCorrectSummary verifies the bracketed attachment
// summary is built from message media counts, covering the singular/plural
// forms and the no-media (empty) case.
func TestAttachmentNoteBuildsCorrectSummary(t *testing.T) {
	cases := []struct {
		name string
		msg  ChatMessage
		want string
	}{
		{"audio+video (the lip sync case)", ChatMessage{Audios: []string{"x"}, Videos: []string{"y"}}, "[Attachments: 1 audio clip, 1 video]"},
		{"single image", ChatMessage{Images: []string{"x"}}, "[Attachments: 1 image]"},
		{"multiple images", ChatMessage{Images: []string{"x", "y", "z"}}, "[Attachments: 3 images]"},
		{"text only", ChatMessage{Content: "hello"}, ""},
		{"empty", ChatMessage{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := attachmentNote(tc.msg, nil); got != tc.want {
				t.Fatalf("attachmentNote = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAudioClipNoteCarriesMeasuredLengths pins the length riding the audio
// part of a media note: one entry per clip in
// order, "unmeasured" where a clip could not be read, and the bare count
// whenever nothing was measured — so every note without a measurement reads
// exactly as before.
func TestAudioClipNoteCarriesMeasuredLengths(t *testing.T) {
	cases := []struct {
		name    string
		count   int
		seconds []float64
		want    string
	}{
		{"one measured clip", 1, []float64{4.376}, "1 audio clip (4.376s)"},
		{"several measured clips", 2, []float64{4.376, 1.071}, "2 audio clips (4.376s, 1.071s)"},
		{"an unmeasured clip keeps its place", 2, []float64{4.376, 0}, "2 audio clips (4.376s, unmeasured)"},
		{"nothing measured is the bare count", 1, []float64{0}, "1 audio clip"},
		{"no measurements at all is the bare count", 2, nil, "2 audio clips"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := audioClipNote(tc.count, tc.seconds); got != tc.want {
				t.Fatalf("audioClipNote(%d, %v) = %q, want %q", tc.count, tc.seconds, got, tc.want)
			}
		})
	}

	own := []string{"data:audio/mpeg;base64,QQ==", "data:audio/mpeg;base64,Qg=="}
	slots := turnMediaSlots{
		audios:       append(append([]string{}, own...), "data:audio/mpeg;base64,Qw=="),
		audioSeconds: []float64{4.376, 1.071, 0},
	}
	messages := []ChatMessage{{Role: "user", Content: "Add 2s of silence.", Audios: own}}

	// The attachment note carries the message's own lengths, in attachment order.
	if got := attachmentNote(ChatMessage{Audios: own, Videos: []string{"v"}}, slotAudioSeconds(slots, len(own))); got != "[Attachments: 2 audio clips (4.376s, 1.071s), 1 video]" {
		t.Fatalf("attachmentNote = %q, want both attached clips' lengths", got)
	}
	// The available-media note carries the fallback clip's length, and stays a
	// count for a clip that could not be read.
	if got := availableMediaNote(slots, messages); got != "[Available media: 1 audio clip]" {
		t.Fatalf("availableMediaNote = %q, want the unreadable fallback clip as a bare count", got)
	}
	slots.audioSeconds[2] = 2.7
	if got := availableMediaNote(slots, messages); got != "[Available media: 1 audio clip (2.7s)]" {
		t.Fatalf("availableMediaNote = %q, want the fallback clip's length", got)
	}

	// End to end: a recorded turn — a 4.376s clip the user @-mentioned —
	// states the length both models need to add 2s to it.
	mentioned := turnMediaSlots{audios: []string{own[0]}, audioSeconds: []float64{4.376}}
	result := messagesWithAttachmentNotes([]ChatMessage{{Role: "user", Content: "Add 2s silent padding to the end of @aud_1a2b3c4d", Audios: own[:1]}}, mentioned, "")
	if want := "[Attachments: 1 audio clip (4.376s)]\nAdd 2s silent padding to the end of @aud_1a2b3c4d"; result[0].Content != want {
		t.Fatalf("latest user content = %q, want %q", result[0].Content, want)
	}
}

// TestMessagesWithAttachmentNotesAnnotatesLatestUserOnly verifies the annotation
// is prepended to the latest user message only (not historical turns, not
// assistant turns), and that the media bytes are stripped. This is the fix for
// conv_603a4d0: without the note, triage couldn't see the lip sync attachments
// and decided no tools were needed.
func TestMessagesWithAttachmentNotesAnnotatesLatestUserOnly(t *testing.T) {
	messages := []ChatMessage{
		{Role: "user", Content: "older turn", Images: []string{"data:image/png;base64,AAA"}}, // historical — no note
		{Role: "assistant", Content: "sure"},                                                 // not a user turn
		{Role: "user", Content: "Lipsync the audio to the video.", Audios: []string{"a"}, Videos: []string{"v"}},
	}
	result := messagesWithAttachmentNotes(messages, turnMediaSlots{}, "")

	// Latest user message (index 2) gets the note and loses the bytes.
	latest := result[2]
	if !strings.HasPrefix(latest.Content, "[Attachments: 1 audio clip, 1 video]") {
		t.Fatalf("latest user content = %q, want it to start with the attachment note", latest.Content)
	}
	if !strings.Contains(latest.Content, "Lipsync the audio to the video.") {
		t.Fatalf("latest user content = %q, original text must survive after the note", latest.Content)
	}
	if len(latest.Audios) > 0 || len(latest.Videos) > 0 {
		t.Fatalf("latest user media must be stripped, got audios=%d videos=%d", len(latest.Audios), len(latest.Videos))
	}

	// Historical user message (index 0) keeps its text but loses bytes — no note.
	older := result[0]
	if older.Content != "older turn" {
		t.Fatalf("older user content = %q, must be unchanged (no annotation)", older.Content)
	}
	if len(older.Images) > 0 {
		t.Fatalf("older user images must be stripped, got %d", len(older.Images))
	}
}

func TestTriageChatTurnDecodeErrorFailsSafe(t *testing.T) {
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":"tools sound useful here"},"done":true,"done_reason":"stop","eval_count":3}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, completion, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "anything"}},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
	if !decision.NeedsTools || decision.Error == "" {
		t.Fatalf("decision = %+v, want fail-safe with recorded decode error", decision)
	}
	if completion.EvalTokens != 3 {
		t.Fatalf("completion tokens = %d, want telemetry preserved on decode failure", completion.EvalTokens)
	}
}

// TestTriageChatTurnRetriesInvalidJSONWithCorrection pins the correction retry:
// a harness model that answers in prose instead of routing (the exact failure
// in conv_b8581c45e97098773e5bd238 — "invalid character 'T'") gets one retry
// whose prompt names the parse error and demands only the JSON object, and a
// valid decision on the retry is used rather than fail-safing.
func TestTriageChatTurnRetriesInvalidJSONWithCorrection(t *testing.T) {
	calls := 0
	var retryBody string
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		data, _ := io.ReadAll(req.Body)
		if calls == 2 {
			retryBody = string(data)
		}
		content := "The poem is a meditation on the church bell's role across a life."
		if calls == 2 {
			content = `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"general knowledge"}`
		}
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":` + strconv.Quote(content) + `},"done":true,"done_reason":"stop","eval_count":3}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "Please explain the poem The Bell by Ralph Waldo Emerson"}},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (initial attempt + correction retry)", calls)
	}
	if decision.Error != "" || decision.NeedsTools {
		t.Fatalf("decision = %+v, want the retried decision parsed, not the fail-safe", decision)
	}
	// The retry must show the model its previous output and the parse error —
	// otherwise a weak model has nothing to correct against.
	if !strings.Contains(retryBody, "The poem is a meditation") {
		t.Fatalf("retry request must echo the invalid first response as the assistant message:\n%s", retryBody)
	}
	if !strings.Contains(retryBody, "Your previous response was not JSON") || !strings.Contains(retryBody, "Respond with ONLY the JSON object") {
		t.Fatalf("retry request must carry the correction prompt naming the parse error:\n%s", retryBody)
	}
}

// TestTriageChatTurnRetryExhaustedFailsSafe: when the correction retry also
// fails to decode, the fail-safe still engages — bounded at two attempts, with
// the exhaustion recorded in the reason.
func TestTriageChatTurnRetryExhaustedFailsSafe(t *testing.T) {
	calls := 0
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":"tools sound useful here"},"done":true,"done_reason":"stop","eval_count":3}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "anything"}},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
	if calls != triageMaxAttempts {
		t.Fatalf("provider calls = %d, want %d (the retry is bounded)", calls, triageMaxAttempts)
	}
	if !decision.NeedsTools || decision.Error == "" {
		t.Fatalf("decision = %+v, want fail-safe with recorded error after the exhausted retry", decision)
	}
	if !strings.Contains(decision.Reason, "after the correction retry") {
		t.Fatalf("reason = %q, want it to record that the retry was exhausted", decision.Reason)
	}
}

// TestTriageChatTurnRecordsStepPerAttempt keeps the one-step-per-provider-call
// telemetry convention across the retry: a correction round for the unparsable
// attempt, then the final attempt carrying the decision — and a failed step for
// the exhausted and provider-error paths.
func TestTriageChatTurnRecordsStepPerAttempt(t *testing.T) {
	triageSteps := func(run HarnessRun) []HarnessStep {
		var steps []HarnessStep
		for _, s := range run.Steps {
			if s.Kind == "triage" {
				steps = append(steps, s)
			}
		}
		return steps
	}

	t.Run("correction then success", func(t *testing.T) {
		calls := 0
		app := NewApp()
		app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			content := "I will just answer directly."
			if calls == 2 {
				content = `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"chat"}`
			}
			body := `{"model":"chat-box-model","message":{"role":"assistant","content":` + strconv.Quote(content) + `},"done":true,"done_reason":"stop","eval_count":1}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		engine := newHarnessEngine(defaultAppConfig(), app)
		run := newHarnessRun("run-retry", "conv-retry")
		decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
			BaseURL:  "http://ollama.test",
			Messages: []ChatMessage{{Role: "user", Content: "hello"}},
		}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, &run, turnMediaSlots{})
		if decision.Error != "" {
			t.Fatalf("decision = %+v, want the retried decision", decision)
		}
		steps := triageSteps(run)
		if len(steps) != 2 {
			t.Fatalf("triage steps = %d, want 2 (one per attempt)", len(steps))
		}
		if steps[0].Status != "completed" || !strings.HasPrefix(steps[0].Summary, "invalid triage decision, correction requested:") {
			t.Fatalf("first attempt step = %+v, want a completed correction round", steps[0])
		}
		if steps[1].Status != "completed" || steps[1].Decision != "text" {
			t.Fatalf("second attempt step = %+v, want the successful decision", steps[1])
		}
	})

	t.Run("retry exhausted records failed final step", func(t *testing.T) {
		app := NewApp()
		app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"model":"chat-box-model","message":{"role":"assistant","content":"prose again"},"done":true,"done_reason":"stop","eval_count":1}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		engine := newHarnessEngine(defaultAppConfig(), app)
		run := newHarnessRun("run-exhausted", "conv-exhausted")
		decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
			BaseURL:  "http://ollama.test",
			Messages: []ChatMessage{{Role: "user", Content: "hello"}},
		}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, &run, turnMediaSlots{})
		if decision.Error == "" {
			t.Fatal("exhausted retry must fail safe with a recorded error")
		}
		steps := triageSteps(run)
		if len(steps) != 2 {
			t.Fatalf("triage steps = %d, want 2", len(steps))
		}
		if steps[1].Status != "failed" || steps[1].Error == "" {
			t.Fatalf("final attempt step = %+v, want a failed step carrying the decode error", steps[1])
		}
	})

	t.Run("provider error records single failed step without retry", func(t *testing.T) {
		calls := 0
		app := NewApp()
		app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("boom")), Header: http.Header{}}, nil
		})
		engine := newHarnessEngine(defaultAppConfig(), app)
		run := newHarnessRun("run-provider", "conv-provider")
		decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
			BaseURL:  "http://ollama.test",
			Messages: []ChatMessage{{Role: "user", Content: "hello"}},
		}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, &run, turnMediaSlots{})
		if !decision.NeedsTools || decision.Error == "" {
			t.Fatalf("decision = %+v, want the provider-failure fail-safe", decision)
		}
		if calls != 1 {
			t.Fatalf("provider calls = %d, want 1 (a dead provider is not retried)", calls)
		}
		steps := triageSteps(run)
		if len(steps) != 1 || steps[0].Status != "failed" {
			t.Fatalf("triage steps = %+v, want a single failed step", steps)
		}
	})
}

// TestTriageChatTurnFailsSafeToVisionWhenImageAttached covers the regression
// behind conv_e403a9baf550bb82b28daf82: when triage fails (either the provider
// call errors or the JSON is unparseable — e.g. truncated by num_predict), the
// fail-safe must lean toward "vision" if the latest user turn carries an image.
// Defaulting to "text" strips the only signal that would have kept the primary
// model's attention on the attachment.
func TestTriageChatTurnFailsSafeToVisionWhenImageAttached(t *testing.T) {
	withImage := ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "describe this", Images: []string{"data:image/png;base64,AAAA"}}},
	}
	textOnly := ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "anything"}},
	}

	t.Run("decode failure with image routes to vision", func(t *testing.T) {
		app := NewApp()
		app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			// Truncated JSON, the exact failure mode in conv_e403a9baf550bb82b28daf82.
			body := `{"model":"chat-box-model","message":{"role":"assistant","content":"{\"needsTools\":true,\"respon"},"done":true,"done_reason":"length","eval_count":256}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		engine := newHarnessEngine(defaultAppConfig(), app)
		decision, _, _ := engine.triageChatTurn(context.Background(), withImage, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
		if !decision.NeedsTools {
			t.Fatal("fail-safe must keep needsTools true so the planner can still run")
		}
		if decision.ResponseMode != "vision" {
			t.Fatalf("responseMode = %q, want vision when an image is attached", decision.ResponseMode)
		}
	})

	t.Run("decode failure without image stays text", func(t *testing.T) {
		app := NewApp()
		app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"model":"chat-box-model","message":{"role":"assistant","content":"{\"needsTools\":true,\"respon"},"done":true,"done_reason":"length","eval_count":256}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		engine := newHarnessEngine(defaultAppConfig(), app)
		decision, _, _ := engine.triageChatTurn(context.Background(), textOnly, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
		if !decision.NeedsTools || decision.ResponseMode != "text" {
			t.Fatalf("decision = %+v, want text fail-safe when no image is attached", decision)
		}
	})

	t.Run("provider failure with image routes to vision", func(t *testing.T) {
		app := NewApp()
		app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("boom")), Header: http.Header{}}, nil
		})
		engine := newHarnessEngine(defaultAppConfig(), app)
		decision, _, _ := engine.triageChatTurn(context.Background(), withImage, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{})
		if !decision.NeedsTools || decision.ResponseMode != "vision" {
			t.Fatalf("decision = %+v, want vision fail-safe when the triage call fails and an image is attached", decision)
		}
		if decision.Error == "" {
			t.Fatal("a hard triage-call failure must still record the underlying error for telemetry")
		}
	})
}

func TestTriageNumPredictBudgetsJSONCompletion(t *testing.T) {
	// Regression for conv_e403a9baf550bb82b28daf82: triage there ended with
	// done_reason "length" at 256 tokens and an "unexpected end of JSON input"
	// decode error. The budget must be large enough for the four-field decision
	// on a wordy harness model.
	if triageNumPredict < 512 {
		t.Fatalf("triageNumPredict = %d, want >= 512 so a wordy harness model can finish the decision JSON", triageNumPredict)
	}
}

func TestToolEvidenceNoteUsesFixedNotesOnly(t *testing.T) {
	if got := toolEvidenceNote(HarnessPreparedTurn{}); got != "" {
		t.Fatalf("note with no tool evidence = %q, want empty", got)
	}
	withResults := toolEvidenceNote(HarnessPreparedTurn{
		ToolResults: []HarnessToolResult{{Name: "read_file", Status: "completed"}},
	})
	if withResults != toolEvidenceSystemNote {
		t.Fatalf("note = %q, want tool evidence note", withResults)
	}
	withInvalidPlan := toolEvidenceNote(HarnessPreparedTurn{PlanValidationErrors: []string{"bad plan"}})
	if withInvalidPlan != invalidPlanSystemNote {
		t.Fatalf("note = %q, want only the invalid-plan note", withInvalidPlan)
	}
	withBoth := toolEvidenceNote(HarnessPreparedTurn{
		ToolResults:          []HarnessToolResult{{Name: "read_file", Status: "completed"}},
		PlanValidationErrors: []string{"bad plan"},
	})
	if withBoth != invalidPlanAfterToolsSystemNote {
		t.Fatalf("note = %q, want mixed tools-ran-but-plan-invalid note", withBoth)
	}
}

// TestPreparedResponseRequestDeliversToolEvidenceAsUserRole reproduces
// conv_339c14b91d95f8a7ec17c527: the primary model (Mistral via OpenRouter)
// crashed with "Unexpected role 'tool' after role 'user'" because tool
// results were appended as bare role:"tool" messages after the user message.
// The fix renders tool evidence as a single user-role message so strict
// providers never reject the ordering.
func TestPreparedResponseRequestDeliversToolEvidenceAsUserRole(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig(), nil)
	req := ChatRequest{
		Model: "primary-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Post to knowledged."},
		},
	}
	preparation := HarnessPreparedTurn{
		ToolResults: []HarnessToolResult{
			{Name: "run_command", Status: "completed", Summary: "command exited with code 0", Result: ToolCommandResult{Command: []string{"kc", "post"}, Stdout: "job id: 12345", ExitCode: 0}},
		},
	}

	result, _ := engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", preparation, nil)
	messages := result.Messages

	// The last message must be user-role, not tool-role.
	lastMsg := messages[len(messages)-1]
	if lastMsg.Role != "user" {
		t.Fatalf("last message role = %q, want 'user' (got messages: %+v)", lastMsg.Role, messages)
	}
	// No tool-role message should appear in the request to the primary model.
	for i, msg := range messages {
		if msg.Role == "tool" {
			t.Fatalf("message %d has role 'tool' — primary model request must not contain tool-role messages: %+v", i, messages)
		}
	}
	// The evidence content must be present.
	if !strings.Contains(lastMsg.Content, "[Tool observations]") {
		t.Fatalf("last message = %q, want [Tool observations] header", lastMsg.Content)
	}
	if !strings.Contains(lastMsg.Content, "job id: 12345") {
		t.Fatalf("last message = %q, want kc command output", lastMsg.Content)
	}
	// The tool-evidence note rides in the message stream (prepended to the
	// evidence user message), NOT in the system prompt — mutating message #0
	// per-turn would invalidate the prefix cache.
	if strings.Contains(result.System, toolEvidenceSystemNote) {
		t.Fatalf("system prompt = %q, must NOT carry the per-turn note (cache invariant)", result.System)
	}
	if !strings.Contains(lastMsg.Content, toolEvidenceSystemNote) {
		t.Fatalf("last message = %q, want tool evidence note prepended", lastMsg.Content)
	}
}

// TestPreparedResponseRequestStripsMediaForNonAudioModel verifies that
// stripUnsupportedMedia removes audio/video bytes the response model cannot
// accept. Without this, a non-audio primary model (e.g. mistral-large on
// OpenRouter, input_modalities text+image+file) rejects the request with "No
// endpoints found that support input audio". This is the regression test for the
// lip sync failure in conv_957f490a. The capability decision is now data-driven
// (architecture.input_modalities) rather than the old "strip when tools ran"
// heuristic, so the test exercises the capability helper directly.
func TestPreparedResponseRequestStripsMediaForNonAudioModel(t *testing.T) {
	// mistral-large: text+image+file, no audio or video.
	model := openRouterModel{
		ID:           "mistralai/mistral-large-2512",
		Architecture: openRouterArchitecture{InputModalities: []string{"text", "image", "file"}},
	}
	if model.acceptsInputModality("audio") {
		t.Fatal("mistral-large should not accept audio input")
	}
	if model.acceptsInputModality("video") {
		t.Fatal("mistral-large should not accept video input")
	}
	if !model.acceptsInputModality("image") {
		t.Fatal("mistral-large should accept image input")
	}
}

// TestPreparedResponseRequestKeepsMediaForAudioModel verifies a model whose
// input_modalities include audio keeps the bytes — the audio-comprehension
// feature relies on this. The capability lookup must not strip media a model
// explicitly supports.
func TestPreparedResponseRequestKeepsMediaForAudioModel(t *testing.T) {
	// gemini-3.6-flash: text+image+video+file+audio.
	model := openRouterModel{
		ID:           "google/gemini-3.6-flash",
		Architecture: openRouterArchitecture{InputModalities: []string{"text", "image", "video", "file", "audio"}},
	}
	if !model.acceptsInputModality("audio") {
		t.Fatal("gemini-3.6-flash should accept audio input")
	}
	if !model.acceptsInputModality("video") {
		t.Fatal("gemini-3.6-flash should accept video input")
	}
}

// TestPreparedResponseRequestKeepsMediaWhenNoApp verifies that with no app
// wired (e.g. a unit test, or a path where capability lookup is unavailable),
// media is left intact — the permissive fallback. A possible 404 is preferred
// over silently dropping media a model could have handled.
func TestPreparedResponseRequestKeepsMediaWhenNoApp(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig(), nil) // nil app → no capability lookup
	req := ChatRequest{
		Model: "primary-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Describe this clip.", Audios: []string{"data:audio/mpeg;base64,AAA"}},
		},
	}
	preparation := HarnessPreparedTurn{}

	result, _ := engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", preparation, nil)
	found := false
	for _, msg := range result.Messages {
		if len(msg.Audios) > 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("audio bytes were stripped with no app — permissive fallback must leave media intact")
	}
}

// TestStripUnsupportedMediaStripsImagesForNonVisionOllamaModel is the
// regression test for conv_43aae839dac1a88cba567c37: a motion-control turn
// (image + video attached) routed and submitted correctly, but the
// final-response call sent the attached PNG to text-only gemma4:e4b-mlx and
// the whole turn died with 400 "this model does not support image input" —
// Ollama rejects image input it can't handle, it does not silently drop the
// bytes. stripUnsupportedMedia must consult /api/show's vision capability and
// strip the images first.
func TestStripUnsupportedMediaStripsImagesForNonVisionOllamaModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/show" {
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"gemma"}}`), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	messages := []ChatMessage{
		{Role: "user", Content: "Make the cartoon character dance.", Images: []string{"data:image/png;base64,AAA"}},
	}
	engine.stripUnsupportedMedia(messages, "gemma4:e4b-mlx", "ollama", "http://ollama.test")
	if len(messages[0].Images) != 0 {
		t.Fatalf("images must be stripped for a text-only Ollama model; got %v", messages[0].Images)
	}
}

// TestStripUnsupportedMediaKeepsImagesForVisionOllamaModel pins the other side
// of the vision gate: a model advertising the "vision" capability keeps the
// images — an unnecessary strip would silently break image-input turns.
func TestStripUnsupportedMediaKeepsImagesForVisionOllamaModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/show" {
			return jsonResponse(`{"capabilities":["vision"],"model_info":{},"details":{"family":"llama"}}`), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	messages := []ChatMessage{
		{Role: "user", Content: "Describe this.", Images: []string{"data:image/png;base64,AAA"}},
	}
	engine.stripUnsupportedMedia(messages, "llama3.2-vision", "ollama", "http://ollama.test")
	if len(messages[0].Images) != 1 {
		t.Fatalf("images must be kept for a vision-capable model; got %v", messages[0].Images)
	}
}

// TestStripUnsupportedMediaKeepsImagesWhenShowFails covers the permissive
// fallback: a failed /api/show lookup must leave the images intact — a possible
// 400 is preferred over silently dropping media a model could have handled.
func TestStripUnsupportedMediaKeepsImagesWhenShowFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Status: "500 Internal Server Error",
			Body: io.NopCloser(strings.NewReader(`{"error":"boom"}`))}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	messages := []ChatMessage{
		{Role: "user", Content: "Describe this.", Images: []string{"data:image/png;base64,AAA"}},
	}
	engine.stripUnsupportedMedia(messages, "gemma4:e4b-mlx", "ollama", "http://ollama.test")
	if len(messages[0].Images) != 1 {
		t.Fatalf("images must survive a failed capability lookup; got %v", messages[0].Images)
	}
}

// TestStripUnsupportedMediaSkipsLookupWithoutImages guards the roundtrip: an
// image-less turn must not pay the /api/show call at all — the vision lookup
// only runs when there is an image to gate.
func TestStripUnsupportedMediaSkipsLookupWithoutImages(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request %s %s — no /api/show call is needed without images", req.Method, req.URL)
		return nil, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	messages := []ChatMessage{{Role: "user", Content: "Plain text turn."}}
	engine.stripUnsupportedMedia(messages, "gemma4:e4b-mlx", "ollama", "http://ollama.test")
}

// TestPreparedResponseRequestInjectsHistoryImage verifies that a turn's
// resolved source image (current attachment or a generated image from history)
// is attached to the last user message so a vision-capable primary model can
// answer questions about a previously generated image — e.g. "describe the
// image you just generated". Covers: injection when the last user message has
// no image, no duplication when it already carries one, and a no-op when no
// image was resolved.
func TestPreparedResponseRequestInjectsHistoryImage(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig(), nil) // nil app → permissive strip (images always kept)
	resolvedImage := "data:image/png;base64,AAAA"

	// Branch 1: last user message has no image → resolved image is injected.
	req := ChatRequest{
		Model: "primary-model",
		Messages: []ChatMessage{
			{Role: "assistant", Content: "Here is the fox you asked for."},
			{Role: "user", Content: "describe the image you just generated"},
		},
	}
	result, _ := engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", HarnessPreparedTurn{}, []string{resolvedImage})
	lastUser := -1
	for i := len(result.Messages) - 1; i >= 0; i-- {
		if result.Messages[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		t.Fatal("no user message in result")
	}
	if len(result.Messages[lastUser].Images) != 1 || result.Messages[lastUser].Images[0] != resolvedImage {
		t.Errorf("injection branch: last user Images = %+v, want [%q]", result.Messages[lastUser].Images, resolvedImage)
	}

	// Branch 2: last user message already has an image → resolved image is NOT
	// duplicated onto it.
	currentImage := "data:image/png;base64,CURRENT"
	req = ChatRequest{
		Model: "primary-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "describe this", Images: []string{currentImage}},
		},
	}
	result, _ = engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", HarnessPreparedTurn{}, []string{resolvedImage})
	lastUser = -1
	for i := len(result.Messages) - 1; i >= 0; i-- {
		if result.Messages[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		t.Fatal("no user message in result")
	}
	if len(result.Messages[lastUser].Images) != 1 || result.Messages[lastUser].Images[0] != currentImage {
		t.Errorf("no-duplicate branch: last user Images = %+v, want exactly [%q] (resolved image must not be appended)", result.Messages[lastUser].Images, currentImage)
	}

	// Branch 3: no resolved image → no injection, last user message unchanged.
	req = ChatRequest{
		Model: "primary-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "describe it"},
		},
	}
	result, _ = engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", HarnessPreparedTurn{}, nil)
	for _, msg := range result.Messages {
		if msg.Role == "user" && len(msg.Images) != 0 {
			t.Errorf("empty-image branch: user message unexpectedly got images %+v", msg.Images)
		}
	}

	// Branch 4: multiple resolved images → all are injected in order (the
	// vision cap was relaxed so users can reference several at once, e.g.
	// "compare @a.png and @b.png"). Nothing is dropped to [0].
	firstImage := "data:image/png;base64,FIRST"
	secondImage := "data:image/png;base64,SECOND"
	req = ChatRequest{
		Model: "primary-model",
		Messages: []ChatMessage{
			{Role: "assistant", Content: "Here are the images."},
			{Role: "user", Content: "compare the two images"},
		},
	}
	result, _ = engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", HarnessPreparedTurn{}, []string{firstImage, secondImage})
	lastUser = -1
	for i := len(result.Messages) - 1; i >= 0; i-- {
		if result.Messages[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		t.Fatal("no user message in result")
	}
	if got := result.Messages[lastUser].Images; len(got) != 2 || got[0] != firstImage || got[1] != secondImage {
		t.Errorf("multi-image branch: last user Images = %+v, want [%q, %q] in order", got, firstImage, secondImage)
	}
}

// TestImageModelAsChatModelDeliversImagesDespiteResponseError reproduces
// conv_4777a3e5a8865dc82d56050b: the user selected an image generation model
// as the primary model (different from the configured image model) and asked
// for an image. The tool path generates the image with the configured image
// model, and the harness model writes the text caption because the primary
// model cannot produce text.
func TestImageModelAsChatModelDeliversImagesDespiteResponseError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "x/z-image-turbo"
	config.Providers.Ollama.Models.Harness = "harness-model"
	config.Providers.Ollama.Models.Image = "flux2-klein"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	imageCalls := 0
	streamCallCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/generate":
			imageCalls++
			var genPayload map[string]any
			genData, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(genData, &genPayload); err != nil {
				t.Fatalf("image request body is not JSON: %v", err)
			}
			if genPayload["model"] != "x/z-image-turbo" {
				t.Fatalf("image generation model = %q, want x/z-image-turbo (primary model, not default)", genPayload["model"])
			}
			body := `{"model":"x/z-image-turbo","image":"iVBORw0KGgo=","done":true}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate the requested image.","reason":"The user asked to create an image."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				if nonStreamCount == 2 {
					plan := `{"brief":"Generate the image and confirm briefly.","needsTools":true,"reason":"Image generation required.","toolCalls":[{"name":"generate_image","content":"a watercolor of a journey"}]}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				plan := `{"brief":"Image generated. Confirm for the user.","needsTools":false,"reason":"Image tool produced the artifact.","toolCalls":[]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			streamCallCount++
			if payload["model"] != "harness-model" {
				t.Fatalf("final response model = %q, want harness-model (primary is image gen, cannot produce text)", payload["model"])
			}
			body := fmt.Sprintln(`{"model":"harness-model","message":{"role":"assistant","content":"Here is the image you requested."},"done":false}`) +
				fmt.Sprintln(`{"model":"harness-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-image-chat-model", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "x/z-image-turbo",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create an image to showcase a journey."},
		},
	})

	if imageCalls != 1 {
		t.Fatalf("image calls = %d, want 1 generate_image call", imageCalls)
	}
	if streamCallCount != 1 {
		t.Fatalf("stream calls = %d, want 1 final response stream (using harness model)", streamCallCount)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turn count = %d, want user and assistant", len(detail.Turns))
	}
	assistant := detail.Turns[1]
	if assistant.Model != "harness-model" {
		t.Fatalf("assistant model = %q, want harness model (primary is image gen, cannot produce text)", assistant.Model)
	}
	images := historyImagesForTest(assistant.Content)
	if len(images) != 1 {
		t.Fatalf("assistant image content = %+v, want one image artifact delivered", assistant.Content)
	}
}

// TestImageGenerationIgnoresCrossProviderChatModel reproduces
// conv_db3e63445e7d37d4874d838d: the chat provider is OpenRouter and the image
// provider is Ollama. The harness model (Ollama) triages the turn as image mode
// and plans a generate_image call. The primary (chat) model is an OpenRouter
// text model unrelated to image generation, so the generate_image tool must use
// the configured Ollama image model — not send the OpenRouter chat model id to
// Ollama's image endpoint (which 404s).
func TestImageGenerationIgnoresCrossProviderChatModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "gemma4:e4b-mlx"
	config.Providers.Ollama.Models.Harness = "gemma4:e4b-mlx"
	config.Providers.Ollama.Models.Image = "x/flux2-klein:4b"
	// Mixed-provider setup: chat on OpenRouter, images on Ollama.
	config.Models.PrimaryProvider = "openrouter"
	config.Models.ImageProvider = "ollama"
	config.Providers.OpenRouter.Enabled = true
	config.Providers.OpenRouter.Primary = "mistralai/mistral-large-2512"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	imageCalls := 0
	streamCallCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/generate":
			imageCalls++
			var genPayload map[string]any
			genData, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(genData, &genPayload); err != nil {
				t.Fatalf("image request body is not JSON: %v", err)
			}
			if got := genPayload["model"]; got != "x/flux2-klein:4b" {
				t.Fatalf("image generation model = %q, want x/flux2-klein:4b (configured Ollama image model, not the OpenRouter chat model)", got)
			}
			body := `{"model":"x/flux2-klein:4b","image":"iVBORw0KGgo=","done":true}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate the requested image.","reason":"The user asked to create an image."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"gemma4:e4b-mlx","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				if nonStreamCount == 2 {
					plan := `{"brief":"Generate the image.","needsTools":true,"reason":"Image generation required.","toolCalls":[{"name":"generate_image","content":"death facing an old frail man","aspectRatio":"16:9"}]}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"gemma4:e4b-mlx","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				plan := `{"brief":"Image generated.","needsTools":false,"reason":"Image tool produced the artifact.","toolCalls":[]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"gemma4:e4b-mlx","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			streamCallCount++
			body := fmt.Sprintln(`{"model":"gemma4:e4b-mlx","message":{"role":"assistant","content":"Here is the image you requested."},"done":false}`) +
				fmt.Sprintln(`{"model":"gemma4:e4b-mlx","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-image-cross-provider", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "mistralai/mistral-large-2512",
		// Chat goes to OpenRouter; the request pins the harness provider to
		// Ollama where gemma4 lives.
		Provider: "openrouter",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create an image of death facing an old frail man in 16x9 dimension."},
		},
	})

	if imageCalls != 1 {
		t.Fatalf("image calls = %d, want 1 generate_image call", imageCalls)
	}
	if streamCallCount != 1 {
		t.Fatalf("stream calls = %d, want 1 final response stream", streamCallCount)
	}
}

// TestImageModelAsChatModelDeliversImagesOnStreamError tests the safety net:
// when both the image model (primary model) and the harness model fail to produce a
// text response, images from the tool path are still delivered with a harness
// notice rather than being silently dropped.
func TestImageModelAsChatModelDeliversImagesOnStreamError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "x/z-image-turbo"
	config.Providers.Ollama.Models.Harness = "harness-model"
	config.Providers.Ollama.Models.Image = "flux2-klein"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	imageCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/generate":
			imageCalls++
			var genPayload map[string]any
			genData, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(genData, &genPayload); err != nil {
				t.Fatalf("image request body is not JSON: %v", err)
			}
			if genPayload["model"] != "x/z-image-turbo" {
				t.Fatalf("image generation model = %q, want x/z-image-turbo (primary model, not default)", genPayload["model"])
			}
			body := `{"model":"x/z-image-turbo","image":"iVBORw0KGgo=","done":true}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate the requested image.","reason":"The user asked to create an image."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				if nonStreamCount == 2 {
					plan := `{"brief":"Generate the image.","needsTools":true,"reason":"Image generation required.","toolCalls":[{"name":"generate_image","content":"a watercolor of a journey"}]}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				plan := `{"brief":"Image generated.","needsTools":false,"reason":"Done.","toolCalls":[]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			// Final response stream fails — harness model is unavailable.
			return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader(`{"error":"model unavailable"}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-image-stream-error", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "x/z-image-turbo",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create an image to showcase a journey."},
		},
	})

	if imageCalls != 1 {
		t.Fatalf("image calls = %d, want 1 generate_image call", imageCalls)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turn count = %d, want user and assistant (images must be saved even on stream error)", len(detail.Turns))
	}
	assistant := detail.Turns[1]
	images := historyImagesForTest(assistant.Content)
	if len(images) != 1 {
		t.Fatalf("assistant image content = %+v, want one image artifact delivered despite stream error", assistant.Content)
	}
	if !strings.Contains(assistant.Content[0].Text, "harness notice") {
		t.Fatalf("assistant text = %q, want harness notice about the response model failure", assistant.Content[0].Text)
	}
}

func TestChatRequestProviderFieldRoundTripsThroughJSON(t *testing.T) {
	req := ChatRequest{Model: "anthropic/claude-3.5-sonnet", Provider: "openrouter"}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	var decoded ChatRequest
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal returned error: %v", err)
	}
	if decoded.Provider != "openrouter" {
		t.Fatalf("decoded.Provider = %q, want openrouter", decoded.Provider)
	}
}

func TestHistoryTurnProviderFieldRoundTripsThroughJSON(t *testing.T) {
	turn := HistoryTurn{ID: "turn_000002", Provider: "openrouter"}
	data, err := json.Marshal(turn)
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	var decoded HistoryTurn
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal returned error: %v", err)
	}
	if decoded.Provider != "openrouter" {
		t.Fatalf("decoded.Provider = %q, want openrouter", decoded.Provider)
	}
}

func TestProviderRegistryResolvesOllama(t *testing.T) {
	app := NewApp()
	provider, err := newProviderRegistry(app).Resolve("ollama", "http://ollama.test")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if provider.ID() != "ollama" {
		t.Fatalf("provider.ID() = %q, want ollama", provider.ID())
	}
}

func TestProviderRegistryResolvesOpenRouterWithStoredKey(t *testing.T) {
	keyring.MockInit()
	if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("saveOpenRouterAPIKey returned error: %v", err)
	}
	app := NewApp()
	provider, err := newProviderRegistry(app).Resolve("openrouter", "")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if provider.ID() != "openrouter" {
		t.Fatalf("provider.ID() = %q, want openrouter", provider.ID())
	}
}

func TestProviderRegistryRejectsUnknownProvider(t *testing.T) {
	app := NewApp()
	if _, err := newProviderRegistry(app).Resolve("carrier-pigeon", ""); !errors.Is(err, errUnknownProvider) {
		t.Fatalf("Resolve error = %v, want errUnknownProvider", err)
	}
}

func TestAppSaveAndHasOpenRouterAPIKey(t *testing.T) {
	keyring.MockInit()
	app := NewApp()
	hasKey, err := app.HasOpenRouterAPIKey()
	if err != nil {
		t.Fatalf("HasOpenRouterAPIKey returned error: %v", err)
	}
	if hasKey {
		t.Fatal("HasOpenRouterAPIKey() = true before any key is saved")
	}
	if err := app.SaveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("SaveOpenRouterAPIKey returned error: %v", err)
	}
	hasKey, err = app.HasOpenRouterAPIKey()
	if err != nil {
		t.Fatalf("HasOpenRouterAPIKey returned error: %v", err)
	}
	if !hasKey {
		t.Fatal("HasOpenRouterAPIKey() = false after saving a key")
	}
	if err := app.SaveOpenRouterAPIKey(""); err != nil {
		t.Fatalf("SaveOpenRouterAPIKey(\"\") returned error: %v", err)
	}
	hasKey, err = app.HasOpenRouterAPIKey()
	if err != nil {
		t.Fatalf("HasOpenRouterAPIKey returned error: %v", err)
	}
	if hasKey {
		t.Fatal("HasOpenRouterAPIKey() = true after saving an empty key (should clear)")
	}
}

func TestProviderRegistryResolveOpenRouterMissingKeyReturnsSentinel(t *testing.T) {
	keyring.MockInit()
	app := NewApp()
	if _, err := newProviderRegistry(app).Resolve("openrouter", ""); !errors.Is(err, errOpenRouterKeyNotConfigured) {
		t.Fatalf("Resolve error = %v, want errOpenRouterKeyNotConfigured", err)
	}
}

// TestHasToolsCapability mirrors the hasImageGenerationCapability pattern:
// tool-capable models advertise "tools" in /api/show's capabilities array.
func TestHasToolsCapability(t *testing.T) {
	tests := []struct {
		name         string
		capabilities []string
		want         bool
	}{
		{"lowercase tools", []string{"tools"}, true},
		{"titlecase Tools", []string{"Tools"}, true},
		{"tools among others", []string{"completion", "tools", "vision"}, true},
		{"image only", []string{"image-generation"}, false},
		{"empty", nil, false},
		{"unrelated", []string{"completion", "vision"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasToolsCapability(tc.capabilities); got != tc.want {
				t.Fatalf("hasToolsCapability(%+v) = %v, want %v", tc.capabilities, got, tc.want)
			}
		})
	}
}

// TestOllamaToolSpecs asserts the registry maps to Ollama's native tools array
// shape, with each spec carrying a name, description, and parameters schema.
func TestOllamaToolSpecs(t *testing.T) {
	registry := filesystemToolRegistry()
	specs := ollamaToolSpecs(registry)
	if len(specs) == 0 {
		t.Fatalf("ollamaToolSpecs returned no specs")
	}
	if len(specs) != len(registry.definitions) {
		t.Fatalf("specs count = %d, want %d (one per definition)", len(specs), len(registry.definitions))
	}
	for index, spec := range specs {
		if spec["type"] != "function" {
			t.Fatalf("specs[%d].type = %v, want \"function\"", index, spec["type"])
		}
		fn, ok := spec["function"].(map[string]any)
		if !ok {
			t.Fatalf("specs[%d].function is not a map", index)
		}
		name, ok := fn["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			t.Fatalf("specs[%d].function.name missing or empty", index)
		}
		definition, exists := registry.Get(name)
		if !exists {
			t.Fatalf("specs[%d] name %q not in registry", index, name)
		}
		if description, _ := fn["description"].(string); description != definition.Description {
			t.Fatalf("specs[%d].function.description = %q, want %q", index, description, definition.Description)
		}
		parameters, ok := fn["parameters"].(map[string]any)
		if !ok {
			t.Fatalf("specs[%d].function.parameters missing or not a map", index)
		}
		if parameters["type"] != "object" {
			t.Fatalf("specs[%d].function.parameters.type = %v, want \"object\"", index, parameters["type"])
		}
	}
}

// TestSanitizeOllamaImages guards against the 400 "illegal base64 data" crash
// from conv_a89e35615db14bdeec29cfff: a hydrated /atelier-artifact/ history URL
// (or any non-base64 reference) must be dropped before reaching Ollama, while a
// data: URL is unwrapped and real base64 is preserved.
func TestSanitizeOllamaImages(t *testing.T) {
	valid := base64.StdEncoding.EncodeToString([]byte("not-really-an-image-but-valid-base64"))
	messages := []ChatMessage{
		{Role: "user", Content: "look", Images: []string{
			"/atelier-artifact/Users/me/.atelier/history/x/artifacts/input_000001_000001.png", // the crash payload
			"data:image/png;base64," + valid,
			valid,
			"https://cdn.example/x.png",
			"   ",
		}},
		{Role: "assistant", Content: "no images"},
	}

	cleaned := sanitizeOllamaImages(messages)
	if got := cleaned[0].Images; len(got) != 2 {
		t.Fatalf("expected 2 valid images kept, got %d: %+v", len(got), got)
	}
	for _, img := range cleaned[0].Images {
		if img != valid {
			t.Errorf("image not normalized to bare base64: %q", img)
		}
	}
	// The original message slice must not be mutated.
	if len(messages[0].Images) != 5 {
		t.Errorf("sanitize mutated the caller's messages: %d images", len(messages[0].Images))
	}
	// The exact crash string must be rejected.
	if normalizeOllamaImage("/atelier-artifact/Users/me/artifacts/a.png") != "" {
		t.Error("an /atelier-artifact/ URL must be dropped, not sent as base64")
	}
}

// TestVideoGenerationToolGating confirms the generate_video tool is registered
// only when a fal video model is configured AND a fal.ai key is present, and
// that the default-model and availability helpers behave.
func TestVideoGenerationToolGating(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	base := defaultAppConfig()
	base.Providers.Fal.VideoModel = ""
	if videoGenerationConfigured(base) {
		t.Fatal("video should not be configured without a fal video model")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), base, nil).Get("generate_video"); ok {
		t.Fatal("generate_video should be absent when unconfigured")
	}

	// Model set but no key → still not configured (would only fail at call time).
	noKey := defaultAppConfig()
	noKey.Providers.Fal.VideoModel = "fal-ai/some/video-model"
	if videoGenerationConfigured(noKey) {
		t.Fatal("video should not be configured without a fal key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), noKey, nil).Get("generate_video"); ok {
		t.Fatal("generate_video should be absent without a fal key")
	}

	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	configured := defaultAppConfig()
	configured.Providers.Fal.VideoModel = "fal-ai/some/video-model"
	if !videoGenerationConfigured(configured) {
		t.Fatal("video should be configured with a fal video model and key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), configured, nil).Get("generate_video"); !ok {
		t.Fatal("generate_video should be registered when configured")
	}
	if got := resolveDefaultVideoModel(configured); got != "fal-ai/some/video-model" {
		t.Fatalf("resolveDefaultVideoModel = %q, want the configured model", got)
	}
	if got := resolveDefaultVideoModel(base); got != defaultFalVideoModel {
		t.Fatalf("resolveDefaultVideoModel fallback = %q, want %q", got, defaultFalVideoModel)
	}
}

// TestSpeechGenerationToolGating confirms generate_speech is registered only
// when a fal speech model is configured AND a fal.ai key is present.
func TestSpeechGenerationToolGating(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	base := defaultAppConfig()
	base.Providers.Fal.AudioModel = ""
	if speechGenerationConfigured(base) {
		t.Fatal("speech should not be configured without a fal speech model")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), base, nil).Get("generate_speech"); ok {
		t.Fatal("generate_speech should be absent when unconfigured")
	}

	// Model set but no key → still not configured (would only fail at call time).
	noKey := defaultAppConfig()
	noKey.Providers.Fal.AudioModel = "fal-ai/some/speech-model"
	if speechGenerationConfigured(noKey) {
		t.Fatal("speech should not be configured without a fal key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), noKey, nil).Get("generate_speech"); ok {
		t.Fatal("generate_speech should be absent without a fal key")
	}

	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	configured := defaultAppConfig()
	configured.Providers.Fal.AudioModel = "fal-ai/some/speech-model"
	if !speechGenerationConfigured(configured) {
		t.Fatal("speech should be configured with a fal speech model and key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), configured, nil).Get("generate_speech"); !ok {
		t.Fatal("generate_speech should be registered when configured")
	}
	if got := resolveDefaultAudioModel(configured); got != "fal-ai/some/speech-model" {
		t.Fatalf("resolveDefaultAudioModel = %q, want the configured model", got)
	}
	if got := resolveDefaultAudioModel(base); got != defaultFalAudioModel {
		t.Fatalf("resolveDefaultAudioModel fallback = %q, want %q", got, defaultFalAudioModel)
	}
}

// TestSoundEffectsGenerationToolGating confirms generate_sound is registered
// only when a fal sound-effects model is configured AND a fal.ai key is
// present — mirroring the speech gate on the soundEffectsModel field.
func TestSoundEffectsGenerationToolGating(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	base := defaultAppConfig()
	base.Providers.Fal.SoundEffectsModel = ""
	if soundEffectsGenerationConfigured(base) {
		t.Fatal("sound effects should not be configured without a fal sound model")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), base, nil).Get("generate_sound"); ok {
		t.Fatal("generate_sound should be absent when unconfigured")
	}

	// Model set but no key → still not configured (would only fail at call time).
	noKey := defaultAppConfig()
	noKey.Providers.Fal.SoundEffectsModel = "fal-ai/some/sound-model"
	if soundEffectsGenerationConfigured(noKey) {
		t.Fatal("sound effects should not be configured without a fal key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), noKey, nil).Get("generate_sound"); ok {
		t.Fatal("generate_sound should be absent without a fal key")
	}

	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	configured := defaultAppConfig()
	configured.Providers.Fal.SoundEffectsModel = "fal-ai/some/sound-model"
	if !soundEffectsGenerationConfigured(configured) {
		t.Fatal("sound effects should be configured with a fal sound model and key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), configured, nil).Get("generate_sound"); !ok {
		t.Fatal("generate_sound should be registered when configured")
	}
	if got := resolveDefaultSoundEffectsModel(configured); got != "fal-ai/some/sound-model" {
		t.Fatalf("resolveDefaultSoundEffectsModel = %q, want the configured model", got)
	}
	if got := resolveDefaultSoundEffectsModel(base); got != defaultFalSoundEffectsModel {
		t.Fatalf("resolveDefaultSoundEffectsModel fallback = %q, want %q", got, defaultFalSoundEffectsModel)
	}
}

// TestMergeAppConfigAudioDurationDefault pins the audio duration settings'
// backfill: "auto" is the default an absent field backfills to (the model
// decides the clip length; each extend model keeps its own behavior), an
// explicit length survives verbatim, and whitespace trims — mirroring the
// video duration backfill.
func TestMergeAppConfigAudioDurationDefault(t *testing.T) {
	empty := AppConfig{}
	merged := mergeAppConfig(empty)
	if merged.Generation.Audio.Duration != defaultFalSoundDuration {
		t.Fatalf("empty config should backfill duration to %q, got %q", defaultFalSoundDuration, merged.Generation.Audio.Duration)
	}
	if merged.Generation.Audio.ExtendDuration != defaultFalAudioExtendDuration {
		t.Fatalf("empty config should backfill extendDuration to %q, got %q", defaultFalAudioExtendDuration, merged.Generation.Audio.ExtendDuration)
	}
	explicit := defaultAppConfig()
	explicit.Generation.Audio.Duration = "22"
	explicit.Generation.Audio.ExtendDuration = "45"
	merged = mergeAppConfig(explicit)
	if merged.Generation.Audio.Duration != "22" || merged.Generation.Audio.ExtendDuration != "45" {
		t.Fatalf("explicit durations must survive merge, got %q/%q", merged.Generation.Audio.Duration, merged.Generation.Audio.ExtendDuration)
	}
	padded := defaultAppConfig()
	padded.Generation.Audio.Duration = " 10 "
	padded.Generation.Audio.ExtendDuration = " 20 "
	if merged := mergeAppConfig(padded); merged.Generation.Audio.Duration != "10" || merged.Generation.Audio.ExtendDuration != "20" {
		t.Fatalf("durations should trim, got %q/%q", merged.Generation.Audio.Duration, merged.Generation.Audio.ExtendDuration)
	}
}

// TestAudioExtendDurationPrecedence pins extend_audio's duration rule: an
// explicit length on the call wins over the configured default; "auto" (on
// either the call or the config, or an empty pre-merge config) sends nothing,
// so each extend flavor keeps its own behavior — the mapped models' built-in
// default, sonauto deciding from the audio.
func TestAudioExtendDurationPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		callDur    string
		configDur  string
		wantToWire string
	}{
		{"call wins", "45", "20", "45"},
		{"config applies", "", "20", "20"},
		{"config auto sends nothing", "", "auto", ""},
		{"empty config sends nothing", "", "", ""},
		{"call auto escapes config", "auto", "20", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawDuration string
			config := defaultAppConfig()
			config.Generation.Audio.ExtendDuration = tc.configDur
			tools := HarnessToolExecutionContext{
				Config:         config,
				AttachedAudios: []string{"data:audio/mpeg;base64,QQ=="},
				GenerateAudioExtend: func(ctx context.Context, req AudioExtendRequest) (GeneratedAudio, error) {
					sawDuration = req.Duration
					return GeneratedAudio{Data: []byte("fake-mp3"), MimeType: "audio/mpeg"}, nil
				},
			}
			call := HarnessToolCall{Name: "extend_audio", Content: "continue in the same style"}
			if tc.callDur != "" {
				call.Duration = tc.callDur
			}
			if _, _, err := extendAudioToolDefinition("fal").Execute(context.Background(), tools, call); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if sawDuration != tc.wantToWire {
				t.Fatalf("GenerateAudioExtend saw duration %q, want %q", sawDuration, tc.wantToWire)
			}
		})
	}
}

// TestSoundEffectsDurationPrecedence pins generate_sound's duration rule: an
// explicit duration on the call wins over the configured default; "auto" (on
// either the call or the config, or an empty pre-merge config) sends no
// duration so the model decides the clip length — the pre-setting behavior.
func TestSoundEffectsDurationPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		callDur    string
		configDur  string
		wantToWire string
	}{
		{"call wins", "12", "22", "12"},
		{"config applies", "", "22", "22"},
		{"config auto sends nothing", "", "auto", ""},
		{"empty config sends nothing", "", "", ""},
		{"call auto escapes config", "auto", "22", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawDuration string
			config := defaultAppConfig()
			config.Generation.Audio.Duration = tc.configDur
			tools := HarnessToolExecutionContext{
				Config: config,
				GenerateAudio: func(ctx context.Context, req AudioGenerateRequest) (GeneratedAudio, error) {
					sawDuration = req.Duration
					return GeneratedAudio{Data: []byte("fake-mp3"), MimeType: "audio/mpeg"}, nil
				},
			}
			call := HarnessToolCall{Name: "generate_sound", Content: "soft rain"}
			if tc.callDur != "" {
				call.Duration = tc.callDur
			}
			if _, _, err := soundEffectsGenerationToolDefinition("fal").Execute(context.Background(), tools, call); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if sawDuration != tc.wantToWire {
				t.Fatalf("GenerateAudio saw duration %q, want %q", sawDuration, tc.wantToWire)
			}
		})
	}
}

// TestMergeAppConfigSeedsSoundEffectsModel pins the one-time migration for
// configs written before the speech/sound split: a configured AudioModel means
// the old combined generate_audio tool was in use, so the sound-effects default
// lights up generate_sound without a Settings visit. A config with no audio
// model at all must stay untouched (no new tools appear), and an explicit
// soundEffectsModel always wins.
func TestMergeAppConfigSeedsSoundEffectsModel(t *testing.T) {
	legacy := defaultAppConfig()
	legacy.Providers.Fal.AudioModel = "fal-ai/elevenlabs/tts/multilingual-v2"
	legacy.Providers.Fal.SoundEffectsModel = ""
	merged := mergeAppConfig(legacy)
	if merged.Providers.Fal.SoundEffectsModel != defaultFalSoundEffectsModel {
		t.Fatalf("merged soundEffectsModel = %q, want the default %q", merged.Providers.Fal.SoundEffectsModel, defaultFalSoundEffectsModel)
	}
	if merged.Providers.Fal.AudioModel != "fal-ai/elevenlabs/tts/multilingual-v2" {
		t.Fatalf("merge must not touch audioModel, got %q", merged.Providers.Fal.AudioModel)
	}

	none := defaultAppConfig()
	none.Providers.Fal.AudioModel = ""
	none.Providers.Fal.SoundEffectsModel = ""
	if merged := mergeAppConfig(none); merged.Providers.Fal.SoundEffectsModel != "" {
		t.Fatalf("no-audio config should gain no soundEffectsModel, got %q", merged.Providers.Fal.SoundEffectsModel)
	}

	explicit := defaultAppConfig()
	explicit.Providers.Fal.AudioModel = "fal-ai/elevenlabs/tts/multilingual-v2"
	explicit.Providers.Fal.SoundEffectsModel = "fal-ai/custom/sound"
	if merged := mergeAppConfig(explicit); merged.Providers.Fal.SoundEffectsModel != "fal-ai/custom/sound" {
		t.Fatalf("explicit soundEffectsModel must win, got %q", merged.Providers.Fal.SoundEffectsModel)
	}
}

// TestMergeAppConfigSeedsAudioCloneModel pins the voice-cloning seed: a
// configured AudioModel means speech generation is in use, so the cloning
// endpoint lights up for attached reference clips without a Settings visit.
// No audio model → no seed (the tool stays unregistered anyway), and an
// explicit audioCloneModel always wins.
func TestMergeAppConfigSeedsAudioCloneModel(t *testing.T) {
	legacy := defaultAppConfig()
	legacy.Providers.Fal.AudioModel = "fal-ai/elevenlabs/tts/multilingual-v2"
	legacy.Providers.Fal.AudioCloneModel = ""
	merged := mergeAppConfig(legacy)
	if merged.Providers.Fal.AudioCloneModel != defaultFalAudioCloneModel {
		t.Fatalf("merged audioCloneModel = %q, want the default %q", merged.Providers.Fal.AudioCloneModel, defaultFalAudioCloneModel)
	}
	if merged.Providers.Fal.AudioModel != "fal-ai/elevenlabs/tts/multilingual-v2" {
		t.Fatalf("merge must not touch audioModel, got %q", merged.Providers.Fal.AudioModel)
	}

	none := defaultAppConfig()
	none.Providers.Fal.AudioModel = ""
	if merged := mergeAppConfig(none); merged.Providers.Fal.AudioCloneModel != "" {
		t.Fatalf("no-audio config should gain no audioCloneModel, got %q", merged.Providers.Fal.AudioCloneModel)
	}

	explicit := defaultAppConfig()
	explicit.Providers.Fal.AudioModel = "fal-ai/elevenlabs/tts/multilingual-v2"
	explicit.Providers.Fal.AudioCloneModel = "fal-ai/custom/clone"
	if merged := mergeAppConfig(explicit); merged.Providers.Fal.AudioCloneModel != "fal-ai/custom/clone" {
		t.Fatalf("explicit audioCloneModel must win, got %q", merged.Providers.Fal.AudioCloneModel)
	}
}

// TestTranscribeAudioToolGating confirms transcribe_audio is registered only
// when a fal.ai key is present. Unlike generate_audio/video, no model needs to
// be configured first — the default (fal-ai/wizper) always applies, so the gate
// is purely the fal key, mirroring imageUpscaleConfigured.
func TestTranscribeAudioToolGating(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	base := defaultAppConfig()
	if transcribeAudioConfigured(base) {
		t.Fatal("transcribe should not be configured without a fal key")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), base, nil).Get("transcribe_audio"); ok {
		t.Fatal("transcribe_audio should be absent without a fal key")
	}

	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	configured := defaultAppConfig()
	if !transcribeAudioConfigured(configured) {
		t.Fatal("transcribe should be configured with a fal key (default model always applies)")
	}
	if _, ok := defaultHarnessToolRegistry(context.Background(), configured, nil).Get("transcribe_audio"); !ok {
		t.Fatal("transcribe_audio should be registered when a fal key is present")
	}
	// A configured override wins over the default; absence falls back to wizper.
	configured.Providers.Fal.TranscribeModel = "fal-ai/other/whisper"
	if got := resolveDefaultTranscribeModel(configured); got != "fal-ai/other/whisper" {
		t.Fatalf("resolveDefaultTranscribeModel = %q, want the configured override", got)
	}
	if got := resolveDefaultTranscribeModel(base); got != defaultFalTranscribeModel {
		t.Fatalf("resolveDefaultTranscribeModel fallback = %q, want %q", got, defaultFalTranscribeModel)
	}
}

// TestMapNativeToolCalls covers converting Ollama's native tool_calls into the
// flat HarnessToolCall shape, including per-call decode errors for malformed
// arguments — mirroring decodeHarnessToolCalls.
func TestMapNativeToolCalls(t *testing.T) {
	t.Run("read_file with path", func(t *testing.T) {
		var call ToolCall
		call.Function.Name = "read_file"
		call.Function.Arguments = json.RawMessage(`{"path":"notes.txt","maxBytes":1024}`)
		calls, problems := mapNativeToolCalls([]ToolCall{call})
		if len(problems) != 0 {
			t.Fatalf("problems = %+v, want none", problems)
		}
		if len(calls) != 1 || calls[0].Name != "read_file" || calls[0].Path != "notes.txt" || calls[0].MaxBytes != 1024 {
			t.Fatalf("calls = %+v, want one read_file{notes.txt,1024}", calls)
		}
	})

	t.Run("run_command with args array", func(t *testing.T) {
		var call ToolCall
		call.Function.Name = "run_command"
		call.Function.Arguments = json.RawMessage(`{"command":"rg","args":["-n","foo","."],"cwd":"src"}`)
		calls, problems := mapNativeToolCalls([]ToolCall{call})
		if len(problems) != 0 {
			t.Fatalf("problems = %+v, want none", problems)
		}
		if calls[0].Command != "rg" || len(calls[0].Args) != 3 || calls[0].Cwd != "src" {
			t.Fatalf("calls = %+v, want command=rg args=[-n foo .] cwd=src", calls)
		}
	})

	t.Run("malformed arguments reported per call", func(t *testing.T) {
		var call ToolCall
		call.Function.Name = "read_file"
		call.Function.Arguments = json.RawMessage(`{not valid json`)
		calls, problems := mapNativeToolCalls([]ToolCall{call})
		if len(calls) != 0 {
			t.Fatalf("calls = %+v, want none for malformed arguments", calls)
		}
		if len(problems) != 1 || !strings.Contains(problems[0], "could not be parsed") {
			t.Fatalf("problems = %+v, want one parse error", problems)
		}
	})

	t.Run("empty", func(t *testing.T) {
		calls, problems := mapNativeToolCalls(nil)
		if calls != nil || problems != nil {
			t.Fatalf("calls=%+v problems=%+v, want nil/nil", calls, problems)
		}
	})
}

// TestHarnessPlansWithNativeToolCalls drives the planner through Ollama's
// native tool-calling path: /api/show advertises the "tools" capability, and
// the planner emits message.tool_calls (not a JSON envelope). It mirrors
// TestHarnessCanRequestSecondToolRound's three-round shape but exercises the
// native fork: round 1 lists files, round 2 reads notes.txt, round 3 closes
// with content only.
func TestHarnessPlansWithNativeToolCalls(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(config.Tools.Filesystem.Root, "notes.txt"), []byte("Native round found this."), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	prepCalls := 0
	nonStreamCount := 0
	var nativePlannerRequests []map[string]any
	var finalRequestPayload map[string]any
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":["tools"],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"text","toolTask":"Discover and read the workspace notes.","reason":"The user asked to use workspace notes."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				prepCalls++
				nativePlannerRequests = append(nativePlannerRequests, payload)
				// Native planner rounds emit message.tool_calls; the closing
				// round emits only content (the brief) and no tool_calls.
				var body string
				switch prepCalls {
				case 1:
					body = `{"model":"harness-model","message":{"role":"assistant","content":"Listing workspace files.","tool_calls":[{"function":{"name":"list_files","arguments":{"path":"."}}}]},"done":true,"done_reason":"stop","eval_count":2}`
				case 2:
					body = `{"model":"harness-model","message":{"role":"assistant","content":"Reading notes.txt.","tool_calls":[{"function":{"name":"read_file","arguments":{"path":"notes.txt"}}}]},"done":true,"done_reason":"stop","eval_count":2}`
				default:
					body = `{"model":"harness-model","message":{"role":"assistant","content":"I have the notes content now."},"done":true,"done_reason":"stop","eval_count":2}`
				}
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			finalRequestPayload = payload
			responseBody := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Native round answer."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(responseBody)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-native-tools", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Use the workspace notes"},
		},
	})

	if prepCalls != 3 {
		t.Fatalf("harness prep calls = %d, want two tool rounds and a closing round", prepCalls)
	}
	// The native planner requests must carry tools and must not carry format.
	if len(nativePlannerRequests) == 0 {
		t.Fatalf("no native planner requests captured")
	}
	for index, request := range nativePlannerRequests {
		if request["tools"] == nil {
			t.Fatalf("native planner request %d carried no tools", index)
		}
		if request["format"] != nil {
			t.Fatalf("native planner request %d carried format, want none", index)
		}
	}
	// The final model never gets tools (Invariant 1).
	if finalRequestPayload["tools"] != nil {
		t.Fatalf("final response request carried tools, want tool-free final model")
	}
	// Tool observations reach the final model as a user-role message.
	observations := ""
	if messages, ok := finalRequestPayload["messages"].([]any); ok {
		for _, message := range messages {
			typed, _ := message.(map[string]any)
			content, _ := typed["content"].(string)
			if role, _ := typed["role"].(string); role == "user" && strings.Contains(content, "[Tool observations]") {
				observations += content
			}
		}
	}
	if !strings.Contains(observations, "Native round found this.") {
		t.Fatalf("tool observations = %q, want notes.txt content", observations)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	harnessRun := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	loop := harnessRun["loop"].(map[string]any)
	if loop["iterations"] != float64(3) {
		t.Fatalf("loop = %+v, want 3 iterations", loop)
	}
	var toolSteps []map[string]any
	for _, raw := range harnessRun["steps"].([]any) {
		step := raw.(map[string]any)
		if step["kind"] == "tool_call" {
			toolSteps = append(toolSteps, step)
		}
	}
	if len(toolSteps) != 2 {
		t.Fatalf("tool steps = %+v, want one step per tool round", toolSteps)
	}
	firstActivities := toolSteps[0]["tools"].([]any)
	secondActivities := toolSteps[1]["tools"].([]any)
	if name, _ := firstActivities[0].(map[string]any)["name"].(string); name != "list_files" {
		t.Fatalf("first round activity = %+v, want list_files", firstActivities[0])
	}
	if name, _ := secondActivities[0].(map[string]any)["name"].(string); name != "read_file" {
		t.Fatalf("second round activity = %+v, want read_file", secondActivities[0])
	}
}

// TestNativeToolsFallsBackWhenCapabilityAbsent asserts that when the harness
// model does not advertise the "tools" capability, the planner uses the
// format-schema path (format present, tools absent) — identical to today.
func TestNativeToolsFallsBackWhenCapabilityAbsent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	var plannerRequest map[string]any
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			// No "tools" capability: should fall back to the format path.
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":["completion"],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"text","toolTask":"Read status.","reason":"Need the file."}`
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				plannerRequest = payload
				// Format-schema path: a JSON envelope closing out immediately.
				plan := `{"brief":"No tools needed.","needsTools":false,"reason":"None.","toolCalls":[]}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			responseBody := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Fallback answer."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(responseBody)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-fallback", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "What is the status?"},
		},
	})

	if plannerRequest == nil {
		t.Fatalf("no planner request captured")
	}
	if plannerRequest["format"] == nil {
		t.Fatalf("planner request carried no format, want the format-schema path")
	}
	if plannerRequest["tools"] != nil {
		t.Fatalf("planner request carried tools, want none (capability absent)")
	}
}

// TestNativeTruncatedPlanRetriesInsteadOfSilentlySucceeding reproduces the
// conv_a8fa3aa5 failure: on the native tool-calling path, a planner response
// that hits the output token limit (done_reason "length") with no surviving
// tool_calls must be treated as a validation error and retried — not silently
// concluded as "needs no tools". Without the truncation guard in
// parseNativePlannerResponse, the loop would exit after one iteration and the
// tool would never run. This is the native-path analog of
// TestHarnessCautionsFinalModelAfterRepeatedInvalidPlans.
func TestNativeTruncatedPlanRetriesInsteadOfSilentlySucceeding(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}

	app := NewApp()
	planningCalls := 0
	streamCalls := 0
	var responseMessages []map[string]any
	var nativeRetryFeedback string
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"capabilities":["tools"],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		case "/api/chat":
			var payload map[string]any
			data, _ := io.ReadAll(req.Body)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("provider request body is not JSON: %v", err)
			}
			if payload["stream"] == false {
				// Only planner requests carry tools; triage and skill-selection
				// do not. Count those specifically so the assertion isn't off
				// by the triage call.
				if payload["tools"] != nil {
					planningCalls++
					// Capture the correction feedback fed back after the first
					// truncated round (the last message in the next request).
					if planningCalls > 1 {
						if messages, ok := payload["messages"].([]any); ok && len(messages) > 0 {
							lastMessage, _ := messages[len(messages)-1].(map[string]any)
							nativeRetryFeedback, _ = lastMessage["content"].(string)
						}
					}
					// Every planner round hits the output limit while reasoning,
					// emitting no tool_calls — the exact failure mode.
					thinking := "I should post the recipes using run_command with kc post, but I need to fit the whole recipe content into the arguments and that is a lot of tokens, so let me think carefully about how to structure this..."
					return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(thinking) + `},"done":true,"done_reason":"length","eval_count":1024}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
				}
				// Triage: no tools needed for this user message would be wrong,
				// so return a tool-path decision to reach the planner.
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"Post the recipes using a command.","reason":"The user asked to post."}`
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":2}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
			}
			streamCalls++
			rawMessages := payload["messages"].([]any)
			responseMessages = make([]map[string]any, len(rawMessages))
			for i, m := range rawMessages {
				responseMessages[i] = m.(map[string]any)
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"I couldn't post this because the harness couldn't assemble the command."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected provider path %q", req.URL.Path)
		}
		return nil, nil
	})

	app.runChatStream(context.Background(), "request-native-truncated", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Post the recipes to knowledged."},
		},
	})

	// The loop must retry up to the step cap rather than silently succeeding
	// after one iteration. Before the fix, planningCalls would be 1.
	if planningCalls != harnessChatMaxSteps {
		t.Fatalf("planningCalls = %d, want %d (retries up to the step cap, not silent success after 1)", planningCalls, harnessChatMaxSteps)
	}
	if streamCalls != 1 {
		t.Fatalf("streamCalls = %d, want final model called once with the invalid-plan note", streamCalls)
	}
	// The final model must be told no tools ran (honest failure reporting).
	// The note rides in the message stream (a trailing user message), not the
	// system prompt — mutating message #0 per-turn would invalidate the prefix
	// cache.
	lastResponseMsg := responseMessages[len(responseMessages)-1]
	lastResponseContent, _ := lastResponseMsg["content"].(string)
	if !strings.Contains(lastResponseContent, "no tools ran") {
		t.Fatalf("last response message = %q, want the invalid-plan note", lastResponseContent)
	}
	// The native correction feedback must mention the output limit so the
	// model is steered toward emitting tool calls first.
	if !strings.Contains(nativeRetryFeedback, "output token limit") {
		t.Fatalf("native retry feedback = %q, want truncated-plan guidance", nativeRetryFeedback)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	harnessRun := detail.Turns[1].ProviderResponse["harnessRun"].(map[string]any)
	loop := harnessRun["loop"].(map[string]any)
	if loop["iterations"] != float64(harnessChatMaxSteps) {
		t.Fatalf("loop iterations = %+v, want %d (retried to the cap)", loop, harnessChatMaxSteps)
	}
}

func TestMergeAppConfigHarnessProvider(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		want     string
	}{
		// A legacy config.json predates the field entirely; it must keep
		// behaving exactly as it did before harness provider selection existed.
		{name: "legacy config defaults to ollama", provider: "", want: "ollama"},
		{name: "openrouter is preserved", provider: "openrouter", want: "openrouter"},
		{name: "unknown id normalizes to ollama", provider: "gemini", want: "ollama"},
		{name: "whitespace is trimmed", provider: "  openrouter  ", want: "openrouter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged := mergeAppConfig(AppConfig{
				Models: ConfigModels{HarnessProvider: tc.provider},
			})
			if merged.Models.HarnessProvider != tc.want {
				t.Fatalf("HarnessProvider = %q, want %q", merged.Models.HarnessProvider, tc.want)
			}
		})
	}
}

func TestResolveHarnessTarget(t *testing.T) {
	config := func(harnessProvider, ollamaHarness, openRouterHarness string) AppConfig {
		return AppConfig{
			Models: ConfigModels{HarnessProvider: harnessProvider},
			Providers: ConfigProviders{
				Ollama:     ConfigOllama{Models: ConfigOllamaModels{Harness: ollamaHarness}},
				OpenRouter: ConfigOpenRouter{Harness: openRouterHarness},
			},
		}
	}

	cases := []struct {
		name            string
		config          AppConfig
		primaryModel    string
		primaryProvider string
		wantModel       string
		wantProvider    string
	}{
		{
			name:         "openrouter harness",
			config:       config("openrouter", "local-model", "anthropic/claude-3.5-sonnet"),
			primaryModel: "primary", primaryProvider: "ollama",
			wantModel: "anthropic/claude-3.5-sonnet", wantProvider: "openrouter",
		},
		{
			name:         "ollama harness",
			config:       config("ollama", "local-model", "anthropic/claude-3.5-sonnet"),
			primaryModel: "primary", primaryProvider: "openrouter",
			wantModel: "local-model", wantProvider: "ollama",
		},
		{
			// The one-model invariant: an unset harness model follows the
			// primary model AND its provider, so a cloud-only setup works.
			name:         "unset openrouter harness follows primary model and provider",
			config:       config("openrouter", "", ""),
			primaryModel: "anthropic/claude-3.5-sonnet", primaryProvider: "openrouter",
			wantModel: "anthropic/claude-3.5-sonnet", wantProvider: "openrouter",
		},
		{
			// The divergence bug this struct exists to prevent: falling back
			// must not pair the primary model with the harness provider.
			name:         "unset openrouter harness never sends an ollama model to openrouter",
			config:       config("openrouter", "", ""),
			primaryModel: "llama3", primaryProvider: "ollama",
			wantModel: "llama3", wantProvider: "ollama",
		},
		{
			name:         "unset ollama harness follows primary",
			config:       config("ollama", "", ""),
			primaryModel: "llama3", primaryProvider: "ollama",
			wantModel: "llama3", wantProvider: "ollama",
		},
		{
			name:         "unset provider treated as ollama",
			config:       config("", "local-model", ""),
			primaryModel: "primary", primaryProvider: "ollama",
			wantModel: "local-model", wantProvider: "ollama",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := newHarnessEngine(tc.config).resolveHarnessTarget(tc.primaryModel, tc.primaryProvider)
			if got.model != tc.wantModel || got.provider != tc.wantProvider {
				t.Fatalf("resolveHarnessTarget = (%q, %q), want (%q, %q)", got.model, got.provider, tc.wantModel, tc.wantProvider)
			}
		})
	}
}

// TestTriageChatTurnRoutesToConfiguredHarnessProvider guards the core of
// harness provider selection: the harness call must reach whichever provider
// the target names, not a hardcoded Ollama client.
func TestTriageChatTurnRoutesToConfiguredHarnessProvider(t *testing.T) {
	keyring.MockInit()
	if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("saveOpenRouterAPIKey returned error: %v", err)
	}
	t.Cleanup(func() { _ = clearOpenRouterAPIKey() })

	var gotHost, gotModel string
	var gotFormat any
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotHost = req.URL.Host
		var payload map[string]any
		_ = json.NewDecoder(req.Body).Decode(&payload)
		gotModel, _ = payload["model"].(string)
		gotFormat = payload["response_format"]
		decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"chat"}`
		body := `{"model":"anthropic/claude-3.5-sonnet","choices":[{"message":{"content":` + strconv.Quote(decision) + `},"finish_reason":"stop"}],"usage":{"completion_tokens":3}}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})

	engine := newHarnessEngine(defaultAppConfig(), app)
	decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "hello"}},
	}, harnessTarget{model: "anthropic/claude-3.5-sonnet", provider: "openrouter"}, nil, nil, turnMediaSlots{})

	if gotHost != "openrouter.ai" {
		t.Fatalf("triage reached host %q, want openrouter.ai — the harness is still pinned to Ollama", gotHost)
	}
	if gotModel != "anthropic/claude-3.5-sonnet" {
		t.Errorf("triage model = %q, want the harness model", gotModel)
	}
	if gotFormat == nil {
		t.Error("triage request to OpenRouter carried no response_format; structured output was dropped")
	}
	if decision.Error != "" || decision.NeedsTools {
		t.Errorf("decision = %+v, want the parsed no-tools decision", decision)
	}
}

func TestSelectSkillForTurnRoutesToConfiguredHarnessProvider(t *testing.T) {
	keyring.MockInit()
	if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("saveOpenRouterAPIKey returned error: %v", err)
	}
	t.Cleanup(func() { _ = clearOpenRouterAPIKey() })

	var gotHost string
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotHost = req.URL.Host
		plan := `{"skillName":"none","reason":"no skill applies"}`
		body := `{"model":"m","choices":[{"message":{"content":` + strconv.Quote(plan) + `},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})

	engine := newHarnessEngine(defaultAppConfig(), app)
	engine.selectSkillForTurn(context.Background(), ChatRequest{
		BaseURL:  "http://ollama.test",
		Messages: []ChatMessage{{Role: "user", Content: "hello"}},
	}, harnessTurnContext{
		SkillIndex: []SkillIndexEntry{{Name: "demo", Description: "a demo skill"}},
		Harness:    harnessTarget{model: "anthropic/claude-3.5-sonnet", provider: "openrouter"},
	}, nil)

	if gotHost != "openrouter.ai" {
		t.Fatalf("skill selection reached host %q, want openrouter.ai — it silently keeps hitting Ollama", gotHost)
	}
}

func TestResponseProviderForFollowsHarnessTargetOnFallback(t *testing.T) {
	config := defaultAppConfig()
	config.Providers.Ollama.Models.Image = "image-model"
	engine := newHarnessEngine(config)

	cloud := harnessTarget{model: "anthropic/claude-3.5-sonnet", provider: "openrouter"}

	// Image captions fall back to the harness model, so they must also fall
	// back to the provider that model lives on.
	if got := engine.responseProviderFor("image", "image-model", "ollama", cloud); got != "openrouter" {
		t.Errorf("image caption provider = %q, want openrouter (the harness provider)", got)
	}
	if got := engine.responseModelFor("image", "image-model", cloud); got != cloud.model {
		t.Errorf("image caption model = %q, want the harness model", got)
	}

	// A text turn on a normal primary model keeps the primary provider.
	if got := engine.responseProviderFor("text", "chat-model", "ollama", cloud); got != "ollama" {
		t.Errorf("text provider = %q, want the primary provider ollama", got)
	}

	// The divergence guard: when the harness target fell back to the primary
	// model on Ollama, captions must not be sent to OpenRouter.
	local := harnessTarget{model: "llama3", provider: "ollama"}
	if got := engine.responseProviderFor("image", "image-model", "ollama", local); got != "ollama" {
		t.Errorf("caption provider = %q, want ollama to match the resolved harness model", got)
	}
}

// TestHarnessProviderUnavailableSurfacesConfigErrors guards against the silent
// degrade: a missing key is deterministic and will never succeed on retry, so
// it must not be left to the fail-safe rails built for flaky model output.
func TestHarnessProviderUnavailableSurfacesConfigErrors(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearOpenRouterAPIKey() })

	app := NewApp()
	engine := newHarnessEngine(defaultAppConfig(), app)

	if err := clearOpenRouterAPIKey(); err != nil {
		t.Fatalf("clearOpenRouterAPIKey returned error: %v", err)
	}
	err := engine.harnessProviderUnavailable(harnessTarget{model: "m", provider: "openrouter"}, "")
	if err == nil {
		t.Fatal("no error for an OpenRouter harness with no key; the turn would silently degrade")
	}
	if !strings.Contains(err.Error(), "harness") {
		t.Errorf("error %q does not mention the harness; the user cannot tell which model is misconfigured", err)
	}

	if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
		t.Fatalf("saveOpenRouterAPIKey returned error: %v", err)
	}
	if err := engine.harnessProviderUnavailable(harnessTarget{model: "m", provider: "openrouter"}, ""); err != nil {
		t.Errorf("configured OpenRouter harness reported unavailable: %v", err)
	}

	// Ollama is reachable-by-assumption: it has no key to check, and a dead
	// endpoint is a runtime failure the existing rails already handle.
	if err := engine.harnessProviderUnavailable(harnessTarget{model: "m", provider: "ollama"}, "http://ollama.test"); err != nil {
		t.Errorf("ollama harness reported unavailable: %v", err)
	}
}

// generateConversationTitle used to call OllamaClient.GenerateChatTitle
// directly with req.Model, which is the *primary* chat model. For an
// OpenRouter primary provider that sent an OpenRouter model name
// ("anthropic/claude-3.5-sonnet") to the local Ollama endpoint; the call
// errored and the title silently degraded to the truncated prompt. Titles must
// route through the provider layer like every other model call.
func TestGenerateConversationTitleRoutesToProvider(t *testing.T) {
	tests := []struct {
		name      string
		provider  string
		model     string
		wantHost  string
		wantPath  string
		respond   func() *http.Response
		wantTitle string
	}{
		{
			name:      "ollama primary hits the ollama endpoint",
			provider:  "ollama",
			model:     "llama3.1",
			wantHost:  "ollama.test",
			wantPath:  "/api/chat",
			respond:   func() *http.Response { return chatCompletion("llama3.1", "Bread Baking Basics") },
			wantTitle: "Bread Baking Basics",
		},
		{
			name:     "openrouter primary hits the openrouter endpoint",
			provider: "openrouter",
			model:    "anthropic/claude-3.5-sonnet",
			wantHost: "openrouter.ai",
			wantPath: "/api/v1/chat/completions",
			respond: func() *http.Response {
				return jsonResponse(`{"model":"anthropic/claude-3.5-sonnet","choices":[{"message":{"content":"Bread Baking Basics"},"finish_reason":"stop"}]}`)
			},
			wantTitle: "Bread Baking Basics",
		},
		{
			name:     "provider error falls back to the prompt",
			provider: "openrouter",
			model:    "anthropic/claude-3.5-sonnet",
			wantHost: "openrouter.ai",
			wantPath: "/api/v1/chat/completions",
			respond: func() *http.Response {
				return jsonResponse(`{"error":{"message":"model not found"}}`)
			},
			wantTitle: "How do I bake sourdough bread?",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keyring.MockInit()
			if err := saveOpenRouterAPIKey("sk-or-test"); err != nil {
				t.Fatalf("saveOpenRouterAPIKey: %v", err)
			}
			t.Cleanup(func() { _ = clearOpenRouterAPIKey() })

			app := NewApp()
			calls := 0
			var gotHost, gotPath, gotModel string
			app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				gotHost = req.URL.Host
				gotPath = req.URL.Path
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatalf("read request body: %v", err)
				}
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Fatalf("unmarshal request body: %v", err)
				}
				gotModel, _ = payload["model"].(string)
				return test.respond(), nil
			})

			config := defaultAppConfig()
			config.Providers.Ollama.BaseURL = "http://ollama.test"
			req := ChatRequest{
				BaseURL:  "http://ollama.test",
				Provider: test.provider,
				Model:    test.model,
				Messages: []ChatMessage{{Role: "user", Content: "How do I bake sourdough bread?"}},
			}

			got := app.generateConversationTitle(config, req, "Start with a sourdough starter.")

			if calls != 1 {
				t.Fatalf("title calls = %d, want 1", calls)
			}
			if gotHost != test.wantHost {
				t.Errorf("request host = %q, want %q", gotHost, test.wantHost)
			}
			if gotPath != test.wantPath {
				t.Errorf("request path = %q, want %q", gotPath, test.wantPath)
			}
			if gotModel != test.model {
				t.Errorf("request model = %q, want %q", gotModel, test.model)
			}
			if got != test.wantTitle {
				t.Errorf("title = %q, want %q", got, test.wantTitle)
			}
		})
	}
}

// TestFalCategoryCacheSharedAndStale verifies the generalized category cache
// behind the Settings listers: one fetch per category per TTL across every
// lister that reads it (the speech lister's two walks included), and a failed
// re-fetch — fal's /v1/models rate limit on the settings load burst — serves
// the stale copy instead of failing the lister, while a category with no
// cached copy still surfaces the error (the audio listers' static fallbacks
// then keep their pickers openable).
func TestFalCategoryCacheSharedAndStale(t *testing.T) {
	calls := map[string]int{}
	failRefetch := false
	app := &App{falCategoryFetch: func(_ context.Context, category string) ([]FalModel, error) {
		calls[category]++
		if failRefetch {
			return nil, errors.New("fal rate limited: Rate limit exceeded")
		}
		return []FalModel{{ID: "fal-ai/test/" + category}}, nil
	}}

	// The voice-design and speech listers both walk text-to-speech; the
	// category is fetched once and shared. The fake's id matches no picker's
	// filter, so the design list is exactly its static default, while the
	// speech list passes the text-to-speech side through unfiltered.
	design, err := app.ListFalVoiceDesignModels()
	if err != nil {
		t.Fatalf("ListFalVoiceDesignModels: %v", err)
	}
	if len(design) != 1 || design[0].ID != defaultFalVoiceDesignModel {
		t.Fatalf("design list = %+v, want the static default (the fake id matches no filter)", design)
	}
	speech, err := app.ListFalSpeechModels()
	if err != nil {
		t.Fatalf("ListFalSpeechModels: %v", err)
	}
	found := false
	for _, model := range speech {
		if model.ID == "fal-ai/test/"+falTextToSpeechCategory {
			found = true
		}
	}
	if !found {
		t.Fatalf("speech list should carry the shared text-to-speech fetch: %+v", speech)
	}
	if calls[falTextToSpeechCategory] != 1 {
		t.Fatalf("text-to-speech fetched %d times, want 1 shared fetch", calls[falTextToSpeechCategory])
	}
	if calls[falTextToAudioCategory] != 1 {
		t.Fatalf("text-to-audio fetched %d times, want 1", calls[falTextToAudioCategory])
	}

	// Expire the cache and fail the re-fetch: the listers serve the stale
	// copy rather than failing.
	failRefetch = true
	app.falCategories = map[string]falCategoryEntry{
		falTextToSpeechCategory: {models: []FalModel{{ID: "stale/tts"}}, fetchedAt: time.Now().Add(-falCategoryCacheTTL - time.Second)},
	}
	speech, err = app.ListFalSpeechModels()
	if err != nil {
		t.Fatalf("stale-serve speech: %v", err)
	}
	found = false
	for _, model := range speech {
		if model.ID == "stale/tts" {
			found = true
		}
	}
	if !found {
		t.Fatalf("speech list should carry the stale copy on a failed re-fetch: %+v", speech)
	}

	// A category with no cached copy surfaces the error (listers without a
	// static fallback propagate it; the ones with one degrade to it).
	if _, err := app.ListFalModels(); err == nil {
		t.Fatal("a category with no cache copy and a failing fetch should error")
	}
}

// TestFalImageToImageCacheSharedAndFiltered verifies the upscale and edit
// listers share a single cached fetch of the image-to-image category and
// partition it correctly, and that the cache refreshes after its TTL.
func TestFalImageToImageCacheSharedAndFiltered(t *testing.T) {
	var calls int
	fake := []FalModel{
		{ID: "fal-ai/esrgan", Tags: []string{"upscaling", "high-res"}},
		{ID: "fal-ai/clarity-upscaler", Tags: []string{"upscaling"}},
		{ID: "bytedance/seedream/v5/pro/edit", Tags: []string{"image-to-image"}},
	}
	app := &App{falCategoryFetch: func(_ context.Context, category string) ([]FalModel, error) {
		if category != falImageUpscalingCategory {
			t.Fatalf("unexpected category %q", category)
		}
		calls++
		return fake, nil
	}}

	up, err := app.ListFalUpscaleModels()
	if err != nil {
		t.Fatalf("ListFalUpscaleModels: %v", err)
	}
	if len(up) != 2 {
		t.Fatalf("upscale list = %d models, want 2 (esrgan, clarity)", len(up))
	}

	ed, err := app.ListFalImageEditModels()
	if err != nil {
		t.Fatalf("ListFalImageEditModels: %v", err)
	}
	if len(ed) != 1 || ed[0].ID != "bytedance/seedream/v5/pro/edit" {
		t.Fatalf("edit list = %+v, want only the seedream edit model", ed)
	}

	if calls != 1 {
		t.Fatalf("the two listers should share one fetch; got %d fetches", calls)
	}

	// After the TTL lapses, the next call re-fetches.
	app.falCategories = map[string]falCategoryEntry{
		falImageUpscalingCategory: {fetchedAt: time.Now().Add(-falCategoryCacheTTL - time.Second)},
	}
	if _, err := app.ListFalUpscaleModels(); err != nil {
		t.Fatalf("refetch: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected a refetch after TTL, got %d fetches", calls)
	}
}

func TestRevealFileCommand(t *testing.T) {
	for _, tc := range []struct {
		goos, wantName string
		wantArgs       []string
	}{
		{"darwin", "open", []string{"-R", "/Users/ana/Downloads/poster.png"}},
		{"linux", "xdg-open", []string{"/Users/ana/Downloads"}},
		{"windows", "explorer", []string{"/Users/ana/Downloads"}},
	} {
		name, args := revealFileCommand(tc.goos, "/Users/ana/Downloads/poster.png")
		if name != tc.wantName || strings.Join(args, "|") != strings.Join(tc.wantArgs, "|") {
			t.Errorf("revealFileCommand(%s) = %s %v, want %s %v", tc.goos, name, args, tc.wantName, tc.wantArgs)
		}
	}
}

func TestRevealFile(t *testing.T) {
	var launched []string
	startErr := error(nil)
	previous := revealFileStart
	revealFileStart = func(name string, args []string) error {
		launched = append([]string{name}, args...)
		return startErr
	}
	t.Cleanup(func() { revealFileStart = previous })
	pinRuntimeGOOS(t, "darwin")
	app := &App{}

	saved := filepath.Join(t.TempDir(), "poster.png")
	if err := os.WriteFile(saved, []byte("png"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := app.RevealFile("  " + saved + " "); err != nil {
		t.Fatalf("RevealFile(saved file) returned %v", err)
	}
	if strings.Join(launched, "|") != "open|-R|"+saved {
		t.Fatalf("launched %v, want open -R on the trimmed path", launched)
	}

	// Refusals never launch anything: a relative path, and a file that was
	// moved or deleted since the save (named, not answered with a folder).
	launched = nil
	if err := app.RevealFile("poster.png"); err == nil || !strings.Contains(err.Error(), "not an absolute path") {
		t.Fatalf("relative path error = %v", err)
	}
	if err := app.RevealFile(filepath.Join(t.TempDir(), "gone.png")); err == nil || !strings.Contains(err.Error(), "gone.png is no longer there") {
		t.Fatalf("missing file error = %v", err)
	}
	if launched != nil {
		t.Fatalf("a refused reveal launched %v", launched)
	}

	// A launch failure (no file manager) is the caller's error.
	startErr = errors.New("executable file not found")
	if err := app.RevealFile(saved); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("launch failure error = %v", err)
	}
}
