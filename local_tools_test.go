package main

// Tests for the local CLI media tool layer (local_tools.go): binary
// detection, the whisper CLI runner (against fake shell-script binaries), the
// transcription provider resolution that routes transcribe_audio between fal
// and the local whisper, and the Settings-facing detection report.
//
// TestMain (helpers_test.go) pins detection off package-wide; these tests
// restore or stub the lookup per test so outcomes never depend on what is
// installed on the machine running `go test`.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"atelier/internal/mediasniff"
	"atelier/internal/mediasniff/mediasnifftest"
)

// withRealLocalLookup restores real PATH lookup for one test.
func withRealLocalLookup(t *testing.T) {
	t.Helper()
	previous := localBinaryLookPath
	localBinaryLookPath = exec.LookPath
	t.Cleanup(func() { localBinaryLookPath = previous })
}

// stubLocalLookup replaces PATH lookup with an explicit name→path table.
func stubLocalLookup(t *testing.T, found map[string]string) {
	t.Helper()
	previous := localBinaryLookPath
	localBinaryLookPath = func(name string) (string, error) {
		if path, ok := found[name]; ok {
			return path, nil
		}
		return "", exec.ErrNotFound
	}
	t.Cleanup(func() { localBinaryLookPath = previous })
}

// pinRuntimeGOOS pins the platform seam (runtimeGOOS) for one test — used to
// exercise the sips-vs-ImageMagick backend selection on any host.
func pinRuntimeGOOS(t *testing.T, goos string) {
	t.Helper()
	previous := runtimeGOOS
	runtimeGOOS = goos
	t.Cleanup(func() { runtimeGOOS = previous })
}

// writeFakeWhisper writes an executable shell script under dir, returning its
// absolute path for a config binary override.
func writeFakeWhisper(t *testing.T, dir, name, script string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// openaiWhisperScript fakes the openai-whisper CLI: it writes the invocation's
// args (prefixed with a stable token) to <output_dir>/<input-basename>.txt —
// exactly where the real CLI leaves its transcript — and a well-formed
// --output_format json document (with word timestamps) beside it for the
// timestamped paths.
const openaiWhisperScript = `#!/bin/sh
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--output_dir" ]; then out="$a"; fi
  prev="$a"
done
base=$(basename "$1"); base="${base%.*}"
printf 'TRANSCRIPT-TOKEN %s' "$*" > "$out/$base.txt"
printf '{"text":"hello world","segments":[{"start":0,"end":1,"text":"hello world","words":[{"word":"hello","start":0,"end":0.5},{"word":"world","start":0.5,"end":1}]}]}' > "$out/$base.json"
`

// cppWhisperScript fakes whisper.cpp's whisper-cli: the transcript lands at
// "<-of value>.txt", and a two-cue WebVTT document at "<-of value>.vtt" for
// the timestamped paths.
const cppWhisperScript = `#!/bin/sh
of=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-of" ]; then of="$a"; fi
  prev="$a"
done
printf 'TRANSCRIPT-TOKEN %s' "$*" > "$of.txt"
printf 'WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nhello\n\n00:00:01.000 --> 00:00:02.000\nworld\n' > "$of.vtt"
`

func wavDataURL() string {
	return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(mediasnifftest.WAV(8000))
}

// m4aDataURL serves an AAC-in-M4A payload — the container extract_audio
// produces and whisper.cpp's bundled decoders cannot read (conv_dc9ece2c).
func m4aDataURL() string {
	return "data:audio/mp4;base64," + base64.StdEncoding.EncodeToString([]byte("fake aac payload"))
}

func TestResolveLocalBinary(t *testing.T) {
	const whisperPath = "/opt/test/bin/whisper"
	const cliPath = "/opt/test/bin/whisper-cli"

	t.Run("first candidate wins", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{"whisper": whisperPath, "whisper-cli": cliPath})
		resolved, ok := resolveLocalBinary(whisperBinarySpec, "")
		if !ok {
			t.Fatal("expected whisper to resolve")
		}
		if resolved.flavor != localWhisperFlavorOpenAI || resolved.path != whisperPath || resolved.source != localBinarySourcePath {
			t.Fatalf("resolved = %+v", resolved)
		}
	})
	t.Run("falls back to whisper-cli", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{"whisper-cli": cliPath})
		resolved, ok := resolveLocalBinary(whisperBinarySpec, "")
		if !ok || resolved.flavor != localWhisperFlavorCPP || resolved.path != cliPath {
			t.Fatalf("resolved = %+v, ok = %v", resolved, ok)
		}
	})
	t.Run("not installed", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{})
		if _, ok := resolveLocalBinary(whisperBinarySpec, ""); ok {
			t.Fatal("expected no resolution without any candidate")
		}
	})
	t.Run("override wins over PATH", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{"whisper": whisperPath, "whisper-cli": cliPath})
		resolved, ok := resolveLocalBinary(whisperBinarySpec, "whisper-cli")
		if !ok || resolved.source != localBinarySourceConfig || resolved.flavor != localWhisperFlavorCPP {
			t.Fatalf("resolved = %+v, ok = %v", resolved, ok)
		}
	})
	t.Run("override that does not resolve", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{"whisper": whisperPath})
		if _, ok := resolveLocalBinary(whisperBinarySpec, "/no/such/whisper"); ok {
			t.Fatal("an unresolvable override must fail, not fall back to PATH")
		}
	})
	t.Run("override with an unrecognized name gets the primary flavor", func(t *testing.T) {
		const custom = "/opt/other/whisper-nightly"
		stubLocalLookup(t, map[string]string{"whisper-nightly": custom})
		resolved, ok := resolveLocalBinary(whisperBinarySpec, "whisper-nightly")
		if !ok || resolved.flavor != localWhisperFlavorOpenAI {
			t.Fatalf("resolved = %+v, ok = %v", resolved, ok)
		}
	})
}

func TestWhisperArgBuilders(t *testing.T) {
	const input = "/tmp/atelier-whisper-in-123/audio.wav"
	const outDir = "/tmp/atelier-whisper-out-456"

	t.Run("openai-whisper full", func(t *testing.T) {
		args, output := whisperOpenAIArgs(input, outDir, "small", "translate", "fr", "")
		want := []string{input, "--output_format", "txt", "--output_dir", outDir, "--model", "small", "--language", "fr", "--task", "translate"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
		if output != filepath.Join(outDir, "audio.txt") {
			t.Fatalf("output = %q", output)
		}
	})
	t.Run("openai-whisper minimal lets the CLI default the model", func(t *testing.T) {
		args, _ := whisperOpenAIArgs(input, outDir, "  ", "", "", "")
		for _, arg := range args {
			if arg == "--model" || arg == "--language" || arg == "--task" {
				t.Fatalf("minimal invocation should carry no model/language/task flag: %v", args)
			}
		}
	})
	t.Run("openai-whisper words switch to json + word timestamps", func(t *testing.T) {
		args, output := whisperOpenAIArgs(input, outDir, "", "", "", "words")
		want := []string{input, "--output_format", "json", "--output_dir", outDir, "--word_timestamps", "True"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
		if output != filepath.Join(outDir, "audio.json") {
			t.Fatalf("output = %q", output)
		}
	})
	t.Run("openai-whisper segments switch to json without the word flag", func(t *testing.T) {
		args, output := whisperOpenAIArgs(input, outDir, "", "", "", "segments")
		for _, arg := range args {
			if arg == "--word_timestamps" {
				t.Fatalf("segments must not request word timestamps: %v", args)
			}
		}
		if !strings.Contains(strings.Join(args, " "), "--output_format json") || output != filepath.Join(outDir, "audio.json") {
			t.Fatalf("args = %v, output = %q", args, output)
		}
	})
	t.Run("whisper-cpp full", func(t *testing.T) {
		args, output := whisperCPPArgs(input, outDir, "/models/ggml-base.en.bin", "translate", "de", "", "")
		want := []string{"-m", "/models/ggml-base.en.bin", "-f", input, "-otxt", "-of", filepath.Join(outDir, "audio"), "-l", "de", "-tr"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
		if output != filepath.Join(outDir, "audio.txt") {
			t.Fatalf("output = %q", output)
		}
	})
	t.Run("whisper-cpp vad model rides --vad and --vad-model", func(t *testing.T) {
		args, _ := whisperCPPArgs(input, outDir, "/models/ggml-large-v3.bin", "translate", "ja", "segments", "/models/ggml-silero-v6.2.0.bin")
		want := []string{"-m", "/models/ggml-large-v3.bin", "-f", input, "-ovtt", "-of", filepath.Join(outDir, "audio"), "-l", "ja", "-tr", "--vad", "--vad-model", "/models/ggml-silero-v6.2.0.bin"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
	})
	t.Run("whisper-cpp empty vad model omits the vad flags", func(t *testing.T) {
		args, _ := whisperCPPArgs(input, outDir, "", "", "", "", "  ")
		if strings.Contains(strings.Join(args, " "), "--vad") {
			t.Fatalf("an empty VAD model must omit the flags: %v", args)
		}
	})
	t.Run("whisper-cpp words use vtt with one-word cues", func(t *testing.T) {
		args, output := whisperCPPArgs(input, outDir, "/models/ggml-base.en.bin", "", "", "words", "")
		want := []string{"-m", "/models/ggml-base.en.bin", "-f", input, "-ovtt", "-of", filepath.Join(outDir, "audio"), "-ml", "1", "-sow"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
		if output != filepath.Join(outDir, "audio.vtt") {
			t.Fatalf("output = %q", output)
		}
	})
	t.Run("whisper-cpp segments use vtt without the word split", func(t *testing.T) {
		args, output := whisperCPPArgs(input, outDir, "", "", "", "segments", "")
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "-ovtt") || strings.Contains(joined, "-ml") || strings.Contains(joined, "-sow") {
			t.Fatalf("segments must use plain vtt cues: %v", args)
		}
		if output != filepath.Join(outDir, "audio.vtt") {
			t.Fatalf("output = %q", output)
		}
	})
	t.Run("whisper-cpp empty model omits -m for the CLI's own default", func(t *testing.T) {
		args, _ := whisperCPPArgs(input, outDir, "", "", "", "", "")
		for _, arg := range args {
			if arg == "-m" {
				t.Fatalf("empty model must omit -m so whisper-cli applies its own default: %v", args)
			}
		}
		want := []string{"-f", input, "-otxt", "-of", filepath.Join(outDir, "audio")}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
	})
	t.Run("transcode builds the 16 kHz mono wav command", func(t *testing.T) {
		args := whisperTranscodeWAVArgs("/tmp/atelier-whisper-in-1/audio.m4a", "/tmp/atelier-whisper-wav-2.wav")
		want := []string{"-y", "-i", "/tmp/atelier-whisper-in-1/audio.m4a", "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "/tmp/atelier-whisper-wav-2.wav"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %v, want %v", args, want)
		}
	})
}

func TestExpandTildePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty stays empty", "", ""},
		{"absolute path unchanged", "/opt/models/ggml-base.en.bin", "/opt/models/ggml-base.en.bin"},
		{"relative path stays for the CLI working directory", "models/ggml-base.en.bin", "models/ggml-base.en.bin"},
		{"openai-whisper size unchanged", "large-v3", "large-v3"},
		{"bare tilde is the home", "~", home},
		{"tilde slash expands against the home", "~/.cache/whisper.cpp/ggml-large-v3.bin", filepath.Join(home, ".cache", "whisper.cpp", "ggml-large-v3.bin")},
		{"tilde with a deeper relative tail", "~/models/ggml-base.en.bin", filepath.Join(home, "models", "ggml-base.en.bin")},
		{"other user's home is out of scope", "~user/model.bin", "~user/model.bin"},
		{"tilde prefix without a slash stays", "~large-v3", "~large-v3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := expandTildePath(tc.in); got != tc.want {
				t.Fatalf("expandTildePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRunLocalWhisperTranscription(t *testing.T) {
	withRealLocalLookup(t)
	dir := t.TempDir()

	newConfig := func() AppConfig {
		config := defaultAppConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "bin"), "whisper", openaiWhisperScript)
		return config
	}

	t.Run("openai-whisper flavor", func(t *testing.T) {
		config := newConfig()
		transcript, argv, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Model: "small", Audio: wavDataURL(), Task: "translate", Language: "fr"})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		for _, want := range []string{"TRANSCRIPT-TOKEN", "--output_format txt", "--model small", "--language fr", "--task translate", ".wav"} {
			if !strings.Contains(transcript.Text, want) {
				t.Errorf("transcript %q missing %q", transcript.Text, want)
			}
		}
		joined := strings.Join(argv, " ")
		for _, want := range []string{"--output_format txt", "--model small", "--language fr", "--task translate"} {
			if !strings.Contains(joined, want) {
				t.Errorf("argv %q missing %q", joined, want)
			}
		}
		if len(argv) == 0 || filepath.Base(argv[0]) != "whisper" {
			t.Errorf("argv = %v, want the resolved whisper binary first", argv)
		}
	})
	t.Run("whisper-cpp flavor", func(t *testing.T) {
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp"), "whisper-cli", cppWhisperScript)
		transcript, argv, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Model: "/models/ggml-base.en.bin", Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		for _, want := range []string{"TRANSCRIPT-TOKEN", "-otxt", "-m /models/ggml-base.en.bin"} {
			if !strings.Contains(transcript.Text, want) {
				t.Errorf("transcript %q missing %q", transcript.Text, want)
			}
		}
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, "-otxt") || strings.Contains(joined, "-ovtt") {
			t.Errorf("argv %q must carry -otxt for a plain turn, never -ovtt", joined)
		}
		if len(argv) == 0 || filepath.Base(argv[0]) != "whisper-cli" {
			t.Errorf("argv = %v, want the resolved whisper-cli binary first", argv)
		}
	})
	t.Run("whisper-cpp tilde model expands before the CLI sees it", func(t *testing.T) {
		// conv_6bce6645 regression: the Settings-configured model
		// "~/.cache/whisper.cpp/ggml-large-v3.bin" (fed straight through as
		// req.Model by the gateway) reached whisper-cli unexpanded and its
		// fopen failed with exit status 3.
		home := t.TempDir()
		t.Setenv("HOME", home)
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-tilde"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Model: "~/.cache/whisper.cpp/ggml-large-v3.bin", Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		want := "-m " + filepath.Join(home, ".cache", "whisper.cpp", "ggml-large-v3.bin")
		if !strings.Contains(transcript.Text, want) {
			t.Fatalf("transcript %q should pass the expanded model path %q", transcript.Text, want)
		}
		if strings.Contains(transcript.Text, "-m ~/") {
			t.Fatalf("transcript %q leaked the unexpanded tilde path", transcript.Text)
		}
	})
	t.Run("whisper-cpp configured vad model expands tilde and rides the command", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-vad"), "whisper-cli", cppWhisperScript)
		config.Providers.Local.Whisper.VADModel = "~/.cache/whisper.cpp/ggml-silero-v6.2.0.bin"
		transcript, argv, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		want := "--vad --vad-model " + filepath.Join(home, ".cache", "whisper.cpp", "ggml-silero-v6.2.0.bin")
		if !strings.Contains(transcript.Text, want) {
			t.Fatalf("transcript %q should pass the expanded VAD model path", transcript.Text)
		}
		if strings.Contains(transcript.Text, "--vad-model ~/") {
			t.Fatalf("transcript %q leaked the unexpanded tilde VAD path", transcript.Text)
		}
		// The returned argv is the turn record's evidence that the VAD model
		// actually reached the CLI — the question a persisted run must answer
		// without re-deriving the config (conv_8ef7cf03a54ec7d30b62bce1).
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, want) {
			t.Fatalf("argv %q must carry the expanded VAD flags", joined)
		}
		if strings.Contains(joined, "--vad-model ~/") {
			t.Fatalf("argv %q leaked the unexpanded tilde VAD path", joined)
		}
	})
	t.Run("openai-whisper ignores the configured vad model with a notice", func(t *testing.T) {
		config := newConfig()
		config.Providers.Local.Whisper.VADModel = "/models/ggml-silero-v6.2.0.bin"
		transcript, argv, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if strings.Contains(transcript.Text, "--vad") {
			t.Fatalf("openai-whisper has no VAD flags — transcript %q must not carry them", transcript.Text)
		}
		if joined := strings.Join(argv, " "); strings.Contains(joined, "--vad") {
			t.Fatalf("openai-whisper argv %q must not carry VAD flags", joined)
		}
		found := false
		for _, notice := range transcript.Notices {
			if strings.Contains(notice, "VAD") {
				found = true
			}
		}
		if !found {
			t.Fatalf("notices = %v, want the whisper.cpp-only VAD note", transcript.Notices)
		}
	})
	t.Run("openai-whisper words parse the json output", func(t *testing.T) {
		config := newConfig()
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL(), Timestamps: "words"})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if transcript.Text != "hello world" {
			t.Errorf("plain transcript = %q", transcript.Text)
		}
		if transcript.Timestamps != "words" {
			t.Errorf("Timestamps = %q, want words", transcript.Timestamps)
		}
		if !strings.Contains(transcript.TimestampedText, "[00:00:00.000 --> 00:00:00.500] hello") ||
			!strings.Contains(transcript.TimestampedText, "[00:00:00.500 --> 00:00:01.000] world") {
			t.Errorf("TimestampedText = %q, want per-word lines", transcript.TimestampedText)
		}
	})
	t.Run("whisper-cpp words parse the vtt output", func(t *testing.T) {
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-ts"), "whisper-cli", cppWhisperScript)
		config.Providers.Local.Whisper.Model = "/models/ggml-base.en.bin"
		transcript, argv, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL(), Timestamps: "words"})
		if joined := strings.Join(argv, " "); !strings.Contains(joined, "-ovtt") {
			t.Errorf("argv %q must carry -ovtt for a timestamped turn", joined)
		}
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if transcript.Timestamps != "words" {
			t.Fatalf("Timestamps = %q, want words", transcript.Timestamps)
		}
		if !strings.Contains(transcript.TimestampedText, "[00:00:00.000 --> 00:00:01.000] hello") ||
			!strings.Contains(transcript.TimestampedText, "[00:00:01.000 --> 00:00:02.000] world") {
			t.Fatalf("TimestampedText = %q, want per-cue lines", transcript.TimestampedText)
		}
		// The plain transcript must be PROSE joined from the cues, never the
		// raw VTT document (conv_4fe9e638 regression).
		if transcript.Text != "hello world" {
			t.Fatalf("plain transcript = %q, want the joined cue text", transcript.Text)
		}
		if strings.Contains(transcript.Text, "WEBVTT") || strings.Contains(transcript.Text, "-->") {
			t.Fatalf("plain transcript leaked the VTT document: %q", transcript.Text)
		}
	})
	t.Run("whisper-cpp empty model uses the cached default when present", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("WHISPER_MODEL", "") // pin the env tier off — hermetic on any machine
		cacheDir := filepath.Join(home, ".cache", "whisper.cpp")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		cached := filepath.Join(cacheDir, "ggml-base.en.bin")
		if err := os.WriteFile(cached, []byte("fake-model"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-cache"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if !strings.Contains(transcript.Text, "-m "+cached) {
			t.Fatalf("transcript %q should pass the cached model path", transcript.Text)
		}
	})
	t.Run("whisper-cpp empty model auto-fills ~/.whisper-base.en.bin", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("WHISPER_MODEL", "") // pin the env tier off — hermetic on any machine
		homeRoot := filepath.Join(home, ".whisper-base.en.bin")
		if err := os.WriteFile(homeRoot, []byte("fake-model"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-homeroot"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if !strings.Contains(transcript.Text, "-m "+homeRoot) {
			t.Fatalf("transcript %q should pass the home-root model path", transcript.Text)
		}
	})
	t.Run("whisper-cpp home-root model outranks the cache", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("WHISPER_MODEL", "")
		homeRoot := filepath.Join(home, ".whisper-base.en.bin")
		if err := os.WriteFile(homeRoot, []byte("fake-model"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		cacheDir := filepath.Join(home, ".cache", "whisper.cpp")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "ggml-base.en.bin"), []byte("fake-model"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-homeroot-cache"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if !strings.Contains(transcript.Text, "-m "+homeRoot) {
			t.Fatalf("transcript %q should prefer the home-root model over the cache", transcript.Text)
		}
	})
	t.Run("whisper-cpp empty model honors WHISPER_MODEL over the cache", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		cacheDir := filepath.Join(home, ".cache", "whisper.cpp")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "ggml-base.en.bin"), []byte("fake-model"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		const envModel = "/env/models/ggml-small.en.bin"
		t.Setenv("WHISPER_MODEL", envModel)
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-env"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if !strings.Contains(transcript.Text, "-m "+envModel) {
			t.Fatalf("transcript %q should pass the WHISPER_MODEL path", transcript.Text)
		}
		if strings.Contains(transcript.Text, "ggml-base.en.bin") {
			t.Fatalf("WHISPER_MODEL must outrank the cache default: %q", transcript.Text)
		}
	})
	t.Run("whisper-cpp explicit Settings model beats WHISPER_MODEL", func(t *testing.T) {
		t.Setenv("WHISPER_MODEL", "/env/models/should-not-win.bin")
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-explicit"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Model: "/models/ggml-base.en.bin", Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if !strings.Contains(transcript.Text, "-m /models/ggml-base.en.bin") {
			t.Fatalf("transcript %q should pass the explicit model", transcript.Text)
		}
		if strings.Contains(transcript.Text, "should-not-win") {
			t.Fatalf("an explicit model must outrank WHISPER_MODEL: %q", transcript.Text)
		}
	})
	t.Run("whisper-cpp empty model with no cache invokes the CLI model-less", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("WHISPER_MODEL", "") // pin the env tier off — hermetic on any machine
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-bare"), "whisper-cli", cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if strings.Contains(transcript.Text, " -m ") || strings.HasPrefix(transcript.Text, "TRANSCRIPT-TOKEN -m") {
			t.Fatalf("transcript %q must not carry -m — whisper-cli applies its own default", transcript.Text)
		}
	})
	t.Run("missing binary", func(t *testing.T) {
		config := newConfig()
		config.Providers.Local.Whisper.Binary = filepath.Join(dir, "no-such-whisper") // deterministic miss
		if _, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()}); err == nil || !strings.Contains(err.Error(), "no local whisper CLI found") {
			t.Fatalf("err = %v, want the install-hint error", err)
		}
	})
	t.Run("non-data-URL input", func(t *testing.T) {
		config := newConfig()
		if _, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: "https://example.com/a.wav"}); err == nil || !strings.Contains(err.Error(), "not a data URL") {
			t.Fatalf("err = %v, want the data-URL error", err)
		}
	})
	t.Run("cli failure surfaces output", func(t *testing.T) {
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "fail"), "whisper", "#!/bin/sh\necho 'boom: bad audio' >&2\nexit 1\n")
		if _, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()}); err == nil || !strings.Contains(err.Error(), "boom: bad audio") {
			t.Fatalf("err = %v, want the CLI output in the error", err)
		}
	})
	t.Run("empty transcript is an error", func(t *testing.T) {
		config := newConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "empty"), "whisper", "#!/bin/sh\n: > /dev/null\nout=\"\"\nprev=\"\"\nfor a in \"$@\"; do\n  if [ \"$prev\" = \"--output_dir\" ]; then out=\"$a\"; fi\n  prev=\"$a\"\ndone\nbase=$(basename \"$1\"); base=\"${base%.*}\"\n: > \"$out/$base.txt\"\n")
		if _, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: wavDataURL()}); err == nil || !strings.Contains(err.Error(), "empty transcript") {
			t.Fatalf("err = %v, want the empty-transcript error", err)
		}
	})
}

// ffmpegTranscodeScript fakes the conversion pass: it records the full argv
// beside the output path (the last argument) and copies the -i source onto it,
// so the test can assert both the flags and which file fed the conversion.
const ffmpegTranscodeScript = `#!/bin/sh
prev=""
input=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then input="$a"; fi
  prev="$a"
done
for a in "$@"; do out="$a"; done
printf 'FFMPEG-TOKEN %s' "$*" > "$out.args"
cp "$input" "$out"
`

// TestWhisperCPPTranscodesUndecodableAudio pins the conv_dc9ece2c fix: an
// AAC/M4A clip (extract_audio's default product) is converted to 16 kHz mono
// WAV through local ffmpeg before whisper.cpp runs, the conversion rides a
// transcript notice, and a missing or failing ffmpeg falls back to the original
// clip — the pre-fix behavior — instead of failing the turn. The openai-whisper
// flavor decodes through its own ffmpeg and never transcodes here.
func TestWhisperCPPTranscodesUndecodableAudio(t *testing.T) {
	// Hermetic model resolution: no cached ggml file may leak in from the dev
	// machine (empty model must stay model-less in the recorded args).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WHISPER_MODEL", "")
	withRealLocalLookup(t)
	dir := t.TempDir()

	t.Run("m4a transcodes through ffmpeg before whisper-cli runs", func(t *testing.T) {
		config := defaultAppConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp"), "whisper-cli", cppWhisperScript)
		config.Providers.Local.FFmpeg.Binary = writeFakeWhisper(t, filepath.Join(dir, "ff"), "ffmpeg", ffmpegTranscodeScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: m4aDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		// whisper-cli was invoked on the converted WAV, never the staged M4A.
		const sep = " -f "
		idx := strings.Index(transcript.Text, sep)
		if idx < 0 {
			t.Fatalf("transcript %q carries no -f input", transcript.Text)
		}
		rest := transcript.Text[idx+len(sep):]
		wavPath := rest[:strings.Index(rest, " ")]
		if !strings.Contains(wavPath, "atelier-whisper-wav-") || !strings.HasSuffix(wavPath, ".wav") {
			t.Fatalf("whisper input = %q, want the converted temp WAV", wavPath)
		}
		if strings.Contains(transcript.Text, ".m4a") {
			t.Fatalf("transcript %q still names the staged M4A", transcript.Text)
		}
		// The conversion command carried whisper's native shape and consumed
		// the staged clip.
		args, err := os.ReadFile(wavPath + ".args")
		if err != nil {
			t.Fatalf("the fake ffmpeg never ran: %v", err)
		}
		for _, want := range []string{"-y", "-vn", "-ac 1", "-ar 16000", "-c:a pcm_s16le", "-i ", "atelier-whisper-in-", ".m4a"} {
			if !strings.Contains(string(args), want) {
				t.Errorf("ffmpeg argv %q missing %q", args, want)
			}
		}
		// The temp WAV is cleaned up with the runner's other temp files.
		if _, err := os.Stat(wavPath); !os.IsNotExist(err) {
			t.Fatalf("converted WAV survived the run: %v", err)
		}
		found := false
		for _, notice := range transcript.Notices {
			if strings.Contains(notice, "16 kHz mono WAV") {
				found = true
			}
		}
		if !found {
			t.Fatalf("notices = %v, want the conversion note", transcript.Notices)
		}
	})

	t.Run("failed transcode falls back to the original clip", func(t *testing.T) {
		config := defaultAppConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-soft"), "whisper-cli", cppWhisperScript)
		config.Providers.Local.FFmpeg.Binary = writeFakeWhisper(t, filepath.Join(dir, "ff-broken"), "ffmpeg", "#!/bin/sh\necho 'conversion boom' >&2\nexit 1\n")
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: m4aDataURL()})
		if err != nil {
			t.Fatalf("a failed conversion must not fail the transcription: %v", err)
		}
		if !strings.Contains(transcript.Text, ".m4a") {
			t.Fatalf("transcript %q should name the original staged clip", transcript.Text)
		}
		if len(transcript.Notices) != 0 {
			t.Fatalf("notices = %v, want none without a conversion", transcript.Notices)
		}
	})

	t.Run("openai-whisper flavor skips the conversion entirely", func(t *testing.T) {
		sentinel := filepath.Join(dir, "ffmpeg-ran")
		config := defaultAppConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "pip"), "whisper", openaiWhisperScript)
		config.Providers.Local.FFmpeg.Binary = writeFakeWhisper(t, filepath.Join(dir, "ff-untouched"), "ffmpeg", "#!/bin/sh\ntouch '"+sentinel+"'\nexit 1\n")
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: m4aDataURL()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		// The pip CLI decodes through its own ffmpeg, so it received the M4A
		// untouched and no conversion pass ran.
		if !strings.Contains(transcript.Text, ".m4a") {
			t.Fatalf("transcript %q should pass the staged M4A through", transcript.Text)
		}
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("the openai-whisper flavor must never invoke Atelier's ffmpeg: %v", err)
		}
	})
}

// TestWhisperCPPNeedsTranscode pins the container gate: miniaudio's bundled
// decoders (WAV/MP3/FLAC) pass through untouched; everything extract_audio,
// convert_audio, or a browser attachment can produce besides them converts.
func TestWhisperCPPNeedsTranscode(t *testing.T) {
	cases := []struct {
		name      string
		mediaType string
		want      bool
	}{
		{"wav passes through", "audio/wav", false},
		{"wav alias passes through", "audio/x-wav", false},
		{"mp3 passes through", "audio/mpeg", false},
		{"flac passes through", "audio/flac", false},
		{"unknown type keeps the attempt-anyway behavior", "", false},
		{"m4a converts", "audio/mp4", true},
		{"m4a alias converts", "audio/x-m4a", true},
		{"aac converts", "audio/aac", true},
		{"ogg converts", "audio/ogg", true},
		{"opus converts", "audio/opus", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := whisperCPPNeedsTranscode(tc.mediaType); got != tc.want {
				t.Fatalf("whisperCPPNeedsTranscode(%q) = %v, want %v", tc.mediaType, got, tc.want)
			}
		})
	}
}

// extendTranscodeScript fakes the extend conversion pass: it records the full
// argv at a path the test chooses (the helper removes its own staging
// directory, so the argv cannot live beside the output) and copies the -i
// source onto the output, so the payload proves which file fed the conversion.
func extendTranscodeScript(argsPath string) string {
	return `#!/bin/sh
prev=""
input=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then input="$a"; fi
  prev="$a"
done
for a in "$@"; do out="$a"; done
printf '%s' "$*" > '` + argsPath + `'
cp "$input" "$out"
`
}

// stubExtendFFmpeg points config's ffmpeg at a fake script and makes that
// exact path resolve through the lookup seam TestMain pins off, so a test
// never depends on a real install.
func stubExtendFFmpeg(t *testing.T, config *AppConfig, dir, name, script string) string {
	t.Helper()
	binary := writeFakeWhisper(t, dir, name, script)
	config.Providers.Local.FFmpeg.Binary = binary
	stubLocalLookup(t, map[string]string{binary: binary})
	return binary
}

// TestCloudExtendUndecodable pins the container gate: the AAC family is the
// one the cloud extend workers' libsndfile cannot read, and every other type —
// a typeless reference included — passes through.
func TestCloudExtendUndecodable(t *testing.T) {
	cases := []struct {
		name      string
		mediaType string
		want      bool
	}{
		{"wav passes through", "audio/wav", false},
		{"mp3 passes through", "audio/mpeg", false},
		{"flac passes through", "audio/flac", false},
		{"ogg passes through", "audio/ogg", false},
		{"opus passes through", "audio/opus", false},
		{"no type keeps the attempt-anyway behavior", "", false},
		{"m4a converts", "audio/mp4", true},
		{"m4a alias converts", "audio/x-m4a", true},
		{"aac converts", "audio/aac", true},
		{"case and padding are ignored", " Audio/MP4 ", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cloudExtendUndecodable(tc.mediaType); got != tc.want {
				t.Fatalf("cloudExtendUndecodable(%q) = %v, want %v", tc.mediaType, got, tc.want)
			}
		})
	}
}

// TestPrepareAudioExtendSource pins conv_78f17db8d3f2125ded13e263's fix: an
// AAC/M4A clip is re-encoded to WAV through local ffmpeg before the cloud
// extend models see it, because their workers decode with libsndfile. Every
// decodable container passes through untouched, and a missing or failing
// ffmpeg keeps the original clip under no notice so the model's own error
// surfaces — the pre-conversion status quo, fail-soft like the whisper pass.
func TestPrepareAudioExtendSource(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m4a := m4aDataURL()
	payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(m4a, "data:audio/mp4;base64,"))
	if err != nil {
		t.Fatalf("decode the M4A fixture: %v", err)
	}
	wantWAV := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(payload)

	t.Run("AAC converts to WAV through ffmpeg", func(t *testing.T) {
		argsPath := filepath.Join(dir, "convert.args")
		config := defaultAppConfig()
		stubExtendFFmpeg(t, &config, filepath.Join(dir, "ff-convert"), "ffmpeg", extendTranscodeScript(argsPath))
		source, notice := prepareAudioExtendSource(ctx, config, m4a)
		if source != wantWAV {
			t.Fatalf("source = %q, want the converted clip as a WAV data URL", source)
		}
		if !strings.Contains(notice, "AAC/M4A to WAV") {
			t.Fatalf("notice = %q, want the conversion note", notice)
		}
		args, err := os.ReadFile(argsPath)
		if err != nil {
			t.Fatalf("the fake ffmpeg never ran: %v", err)
		}
		for _, want := range []string{"-y -i ", "-vn", "-c:a pcm_s16le", "atelier-extend-transcode-", "/source.m4a ", "/source.wav"} {
			if !strings.Contains(string(args), want) {
				t.Errorf("ffmpeg argv %q missing %q", args, want)
			}
		}
		// Nothing outlives the conversion: the staged M4A and the WAV go with
		// the staging directory.
		if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "atelier-extend-transcode-*")); len(left) != 0 {
			t.Fatalf("the staging directory survived the conversion: %v", left)
		}
	})

	t.Run("an artifact-path AAC source converts too", func(t *testing.T) {
		clip := filepath.Join(dir, "clip.m4a")
		if err := os.WriteFile(clip, payload, 0o644); err != nil {
			t.Fatalf("write the clip: %v", err)
		}
		argsPath := filepath.Join(dir, "path.args")
		config := defaultAppConfig()
		stubExtendFFmpeg(t, &config, filepath.Join(dir, "ff-path"), "ffmpeg", extendTranscodeScript(argsPath))
		source, notice := prepareAudioExtendSource(ctx, config, artifactPrefix+clip)
		if source != wantWAV || !strings.Contains(notice, "AAC/M4A to WAV") {
			t.Fatalf("source = %q notice = %q, want the artifact converted under the note", source, notice)
		}
		if args, err := os.ReadFile(argsPath); err != nil || !strings.Contains(string(args), "/source.m4a ") {
			t.Fatalf("ffmpeg argv = %q err=%v, want the artifact staged under its own extension", args, err)
		}
	})

	t.Run("decodable containers pass through untouched", func(t *testing.T) {
		sentinel := filepath.Join(dir, "ffmpeg-ran")
		config := defaultAppConfig()
		stubExtendFFmpeg(t, &config, filepath.Join(dir, "ff-untouched"), "ffmpeg", "#!/bin/sh\ntouch '"+sentinel+"'\nexit 1\n")
		for _, source := range []string{
			wavDataURL(),
			"data:audio/mpeg;base64,QUJD",
			"data:audio/flac;base64,QUJD",
			"data:audio/ogg;base64,QUJD",
			"QUJD", // bare base64 names no container
		} {
			if got, notice := prepareAudioExtendSource(ctx, config, source); got != source || notice != "" {
				t.Fatalf("source %q: got %q notice %q, want it untouched", source, got, notice)
			}
		}
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
			t.Fatal("ffmpeg must not run for a container the models decode")
		}
	})

	t.Run("a failing ffmpeg keeps the original clip", func(t *testing.T) {
		config := defaultAppConfig()
		stubExtendFFmpeg(t, &config, filepath.Join(dir, "ff-broken"), "ffmpeg", "#!/bin/sh\necho 'conversion boom' >&2\nexit 1\n")
		if got, notice := prepareAudioExtendSource(ctx, config, m4a); got != m4a || notice != "" {
			t.Fatalf("got %q notice %q, want the original clip under no notice", got, notice)
		}
	})

	t.Run("no ffmpeg keeps the original clip", func(t *testing.T) {
		stubLocalLookup(t, nil)
		if got, notice := prepareAudioExtendSource(ctx, defaultAppConfig(), m4a); got != m4a || notice != "" {
			t.Fatalf("got %q notice %q, want the original clip under no notice", got, notice)
		}
	})

	t.Run("an empty source stays empty", func(t *testing.T) {
		if got, notice := prepareAudioExtendSource(ctx, defaultAppConfig(), "  "); got != "" || notice != "" {
			t.Fatalf("got %q notice %q, want nothing", got, notice)
		}
	})
}

// TestPrepareAudioExtendSourceRealFFmpeg runs the conversion through a real
// ffmpeg when one is installed: an AAC clip becomes a WAV the pure-Go sniffer
// can measure, which the fake-ffmpeg subtests above cannot show.
func TestPrepareAudioExtendSourceRealFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg on PATH")
	}
	dir := t.TempDir()
	m4a := filepath.Join(dir, "tone.m4a")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=0.5", "-c:a", "aac", m4a).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg could not synthesize the fixture: %v (%s)", err, out)
	}
	clip, err := os.ReadFile(m4a)
	if err != nil {
		t.Fatalf("read the fixture: %v", err)
	}
	withRealLocalLookup(t)
	source, notice := prepareAudioExtendSource(context.Background(), defaultAppConfig(),
		"data:audio/mp4;base64,"+base64.StdEncoding.EncodeToString(clip))
	if !strings.Contains(notice, "AAC/M4A to WAV") {
		t.Fatalf("notice = %q, want the conversion note", notice)
	}
	converted, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(source, "data:audio/wav;base64,"))
	if err != nil {
		t.Fatalf("decode the converted clip: %v", err)
	}
	seconds, ok := mediasniff.AudioDuration(converted)
	if !ok || !strings.HasPrefix(string(converted), "RIFF") || seconds < 0.4 || seconds > 0.6 {
		t.Fatalf("converted clip = %d bytes starting %q measuring %v (readable=%v), want about 0.5s of RIFF/WAV",
			len(converted), converted[:4], seconds, ok)
	}
}

// TestAudioUploadFilename pins the upload name: the hosted URL's extension is
// what the decoder on the other end sees, so an upload takes the extension of
// the container its reference declares and .mp3 only when it names none.
func TestAudioUploadFilename(t *testing.T) {
	for _, tc := range []struct{ name, reference, want string }{
		{"m4a data URL", m4aDataURL(), "source-audio.m4a"},
		{"wav data URL", wavDataURL(), "source-audio.wav"},
		{"artifact path", artifactPrefix + filepath.Join(t.TempDir(), "clip.flac"), "source-audio.flac"},
		{"bare base64", "QUJD", "source-audio.mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := audioUploadFilename("source-audio", tc.reference); got != tc.want {
				t.Fatalf("audioUploadFilename(%q) = %q, want %q", tc.reference, got, tc.want)
			}
		})
	}
}

// TestResolveTranscriptionProvider pins the routing rules: explicit choice
// wins, auto prefers fal when a key exists (existing behavior), else a
// detected local whisper so a fal-less machine still transcribes.
func TestResolveTranscriptionProvider(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	t.Run("explicit fal survives without a key", func(t *testing.T) {
		config := defaultAppConfig()
		config.Models.TranscriptionProvider = transcriptionProviderFal
		if got := resolveTranscriptionProvider(config); got != transcriptionProviderFal {
			t.Fatalf("provider = %q", got)
		}
	})
	t.Run("explicit local survives without a binary", func(t *testing.T) {
		config := defaultAppConfig()
		config.Models.TranscriptionProvider = transcriptionProviderLocalWhisper
		if got := resolveTranscriptionProvider(config); got != transcriptionProviderLocalWhisper {
			t.Fatalf("provider = %q", got)
		}
	})
	t.Run("auto prefers fal when a key exists", func(t *testing.T) {
		if err := saveFalAPIKey("fal-test-key"); err != nil {
			t.Fatalf("saveFalAPIKey: %v", err)
		}
		stubLocalLookup(t, map[string]string{"whisper": "/opt/test/bin/whisper"})
		if got := resolveTranscriptionProvider(defaultAppConfig()); got != transcriptionProviderFal {
			t.Fatalf("provider = %q, want fal", got)
		}
	})
	t.Run("auto falls back to a detected local whisper", func(t *testing.T) {
		if err := clearFalAPIKey(); err != nil {
			t.Fatalf("clearFalAPIKey: %v", err)
		}
		stubLocalLookup(t, map[string]string{"whisper": "/opt/test/bin/whisper"})
		if got := resolveTranscriptionProvider(defaultAppConfig()); got != transcriptionProviderLocalWhisper {
			t.Fatalf("provider = %q, want local-whisper", got)
		}
	})
	t.Run("auto with neither falls back to fal", func(t *testing.T) {
		if err := clearFalAPIKey(); err != nil {
			t.Fatalf("clearFalAPIKey: %v", err)
		}
		stubLocalLookup(t, map[string]string{})
		if got := resolveTranscriptionProvider(defaultAppConfig()); got != transcriptionProviderFal {
			t.Fatalf("provider = %q, want fal", got)
		}
	})
	t.Run("unknown value behaves like auto", func(t *testing.T) {
		if err := clearFalAPIKey(); err != nil {
			t.Fatalf("clearFalAPIKey: %v", err)
		}
		config := defaultAppConfig()
		config.Models.TranscriptionProvider = "bogus"
		stubLocalLookup(t, map[string]string{"whisper": "/opt/test/bin/whisper"})
		if got := resolveTranscriptionProvider(config); got != transcriptionProviderLocalWhisper {
			t.Fatalf("provider = %q, want local-whisper", got)
		}
	})
}

func TestTranscribeAudioConfiguredLocalWhisper(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	t.Run("local whisper lights the tool without a fal key", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{"whisper": "/opt/test/bin/whisper"})
		config := defaultAppConfig()
		if !transcribeAudioConfigured(config) {
			t.Fatal("transcribe should be configured when a local whisper is detected")
		}
		definition, ok := defaultHarnessToolRegistry(context.Background(), config, nil).Get("transcribe_audio")
		if !ok {
			t.Fatal("transcribe_audio should be registered via the local whisper")
		}
		if !strings.Contains(definition.Description, "locally installed whisper CLI") {
			t.Fatalf("description should name the local backend:\n%s", definition.Description)
		}
	})
	t.Run("explicit local selection without a binary keeps the tool off", func(t *testing.T) {
		config := defaultAppConfig()
		config.Models.TranscriptionProvider = transcriptionProviderLocalWhisper
		if transcribeAudioConfigured(config) {
			t.Fatal("transcribe must not be offered when the local backend cannot run")
		}
		if _, ok := defaultHarnessToolRegistry(context.Background(), config, nil).Get("transcribe_audio"); ok {
			t.Fatal("transcribe_audio should be absent without a whisper binary")
		}
	})
	t.Run("local activity command", func(t *testing.T) {
		config := defaultAppConfig()
		config.Models.TranscriptionProvider = transcriptionProviderLocalWhisper
		definition := transcribeAudioToolDefinition(config)
		result := HarnessToolResult{Result: ToolTranscribeResult{Model: "small", Transcript: "hi"}}
		if got := definition.Activity(result).Command; strings.Join(got, " ") != "whisper transcribe small" {
			t.Fatalf("command = %v", got)
		}
		result.Result = ToolTranscribeResult{Transcript: "hi"} // empty model: the CLI default
		if got := definition.Activity(result).Command; strings.Join(got, " ") != "whisper transcribe" {
			t.Fatalf("command = %v, want no empty model tail", got)
		}
	})
}

func TestDetectLocalToolsReport(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	t.Run("detected whisper without a fal key resolves local", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{"whisper": "/opt/test/bin/whisper"})
		report := detectLocalTools(defaultAppConfig(), LocalToolOverrides{})
		if report.TranscriptionProvider != transcriptionProviderLocalWhisper {
			t.Fatalf("provider = %q, want local-whisper", report.TranscriptionProvider)
		}
		// The registry now covers whisper, ffmpeg, and ffprobe; find the entry
		// by key rather than assuming position or count.
		var whisper LocalBinaryStatus
		found := false
		for _, status := range report.Binaries {
			if status.Key == "whisper" {
				whisper, found = status, true
			}
		}
		if !found || !whisper.Available {
			t.Fatalf("binaries = %+v", report.Binaries)
		}
		if whisper.Path != "/opt/test/bin/whisper" || whisper.Flavor != localWhisperFlavorOpenAI {
			t.Fatalf("status = %+v", whisper)
		}
		if !strings.Contains(whisper.Detail, "/opt/test/bin/whisper") {
			t.Fatalf("detail should name the path: %q", whisper.Detail)
		}
	})
	t.Run("fal key resolves fal", func(t *testing.T) {
		if err := saveFalAPIKey("fal-test-key"); err != nil {
			t.Fatalf("saveFalAPIKey: %v", err)
		}
		stubLocalLookup(t, map[string]string{"whisper": "/opt/test/bin/whisper"})
		report := detectLocalTools(defaultAppConfig(), LocalToolOverrides{})
		if report.TranscriptionProvider != transcriptionProviderFal {
			t.Fatalf("provider = %q, want fal", report.TranscriptionProvider)
		}
	})
	t.Run("missing whisper carries an install hint", func(t *testing.T) {
		stubLocalLookup(t, map[string]string{})
		report := detectLocalTools(defaultAppConfig(), LocalToolOverrides{})
		if report.Binaries[0].Available {
			t.Fatal("whisper should be unavailable")
		}
		if !strings.Contains(report.Binaries[0].Detail, "pip install") {
			t.Fatalf("detail should tell the user how to install: %q", report.Binaries[0].Detail)
		}
	})
	t.Run("unsaved UI override is reflected", func(t *testing.T) {
		// PATH has no candidate; only the override name resolves, so the report
		// must show the config source and the whisper-cli dialect.
		stubLocalLookup(t, map[string]string{"whisper-cli": "/opt/test/bin/whisper-cli"})
		report := detectLocalTools(defaultAppConfig(), LocalToolOverrides{Binaries: map[string]string{"whisper": "whisper-cli"}})
		status := report.Binaries[0]
		if !status.Available || status.Source != localBinarySourceConfig || status.Flavor != localWhisperFlavorCPP {
			t.Fatalf("status = %+v", status)
		}
		if !strings.Contains(status.Detail, "configured binary") {
			t.Fatalf("detail should name the configured source: %q", status.Detail)
		}
	})
}

func TestToolGatewayWiresLocalWhisper(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })
	withRealLocalLookup(t)

	dir := t.TempDir()
	config := defaultAppConfig()
	config.Models.TranscriptionProvider = transcriptionProviderLocalWhisper
	config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, dir, "whisper", openaiWhisperScript)

	gateway := newToolGateway(nil, config)
	if gateway.tools.TranscribeAudioLocal == nil {
		t.Fatal("gateway should wire local whisper transcription")
	}
	if gateway.tools.TranscribeAudio != nil {
		t.Fatal("fal transcription must stay unwired without a key (and app)")
	}
	transcript, argv, err := gateway.tools.TranscribeAudioLocal(context.Background(), TranscribeAudioRequest{Audio: wavDataURL()})
	if err != nil {
		t.Fatalf("TranscribeAudioLocal: %v", err)
	}
	if !strings.Contains(transcript.Text, "TRANSCRIPT-TOKEN") {
		t.Fatalf("transcript = %q", transcript.Text)
	}
	if joined := strings.Join(argv, " "); !strings.Contains(joined, "--output_format txt") {
		t.Fatalf("hook argv %q missing the openai-whisper flags", joined)
	}

	notFound := defaultAppConfig()
	notFound.Models.TranscriptionProvider = transcriptionProviderLocalWhisper
	notFound.Providers.Local.Whisper.Binary = filepath.Join(dir, "no-such-whisper") // deterministic miss
	if newToolGateway(nil, notFound).tools.TranscribeAudioLocal != nil {
		t.Fatal("gateway must not wire local transcription without a resolvable binary")
	}
}

func TestMergeAppConfigLocalTools(t *testing.T) {
	t.Run("provider normalization", func(t *testing.T) {
		for _, tc := range []struct{ in, want string }{
			{"local-whisper", transcriptionProviderLocalWhisper},
			{"fal", transcriptionProviderFal},
			{"  fal  ", transcriptionProviderFal},
			{"", ""},
			{"bogus", ""},
		} {
			config := defaultAppConfig()
			config.Models.TranscriptionProvider = tc.in
			if got := mergeAppConfig(config).Models.TranscriptionProvider; got != tc.want {
				t.Errorf("merge(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})
	t.Run("whisper fields are trimmed, never defaulted", func(t *testing.T) {
		config := defaultAppConfig()
		config.Providers.Local.Whisper.Binary = "  /opt/bin/whisper  "
		config.Providers.Local.Whisper.Model = " small.en "
		merged := mergeAppConfig(config)
		if merged.Providers.Local.Whisper.Binary != "/opt/bin/whisper" || merged.Providers.Local.Whisper.Model != "small.en" {
			t.Fatalf("merged whisper config = %+v", merged.Providers.Local.Whisper)
		}
		empty := mergeAppConfig(defaultAppConfig())
		if empty.Providers.Local.Whisper.Binary != "" || empty.Providers.Local.Whisper.Model != "" {
			t.Fatalf("empty whisper config must stay empty, got %+v", empty.Providers.Local.Whisper)
		}
	})
}

// TestHarnessTranscribesViaLocalWhisper drives a full turn with transcribe_audio
// routed to a fake local whisper — no fal key anywhere. Pins the whole chain:
// provider-aware registry gate, gateway wiring, the runner, and the transcript
// reaching the final model as tool evidence.
func TestHarnessTranscribesViaLocalWhisper(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	withRealLocalLookup(t)

	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	whisperBin := writeFakeWhisper(t, filepath.Join(home, "bin"), "whisper", openaiWhisperScript)
	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	config.Models.TranscriptionProvider = transcriptionProviderLocalWhisper
	config.Providers.Local.Whisper.Binary = whisperBin
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	var finalBodies []string
	app := NewApp()
	harnessCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				switch payload["model"] {
				case "harness-model":
					harnessCalls++
					switch harnessCalls {
					case 1: // triage
						return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"text","toolTask":"Transcribe the attached clip.","reason":"The user attached audio and asked for a transcript."}`), nil
					case 2: // plan
						return chatCompletion("harness-model", `{"brief":"Transcribe the clip with word timestamps.","needsTools":true,"reason":"transcribe","toolCalls":[{"name":"transcribe_audio","timestamps":"words"}]}`), nil
					case 3:
						return chatCompletion("harness-model", `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`), nil
					}
					t.Fatalf("unexpected harness call #%d", harnessCalls)
					return nil, nil
				default:
					// Title generation runs once, on the primary model, after
					// turn 1.
					return chatCompletion("chat-box-model", `"Transcript"`), nil
				}
			}
			encoded, _ := json.Marshal(payload)
			finalBodies = append(finalBodies, string(encoded))
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the transcript."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}},
			}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-transcribe-local", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Transcribe this voice memo.",
			Audios:  []string{wavDataURL()},
		}},
	})

	if len(finalBodies) == 0 {
		t.Fatal("the final model was never called")
	}
	joined := strings.Join(finalBodies, "\n")
	if !strings.Contains(joined, "hello world") {
		t.Fatal("the local whisper transcript never reached the final model as tool evidence")
	}
	// The evidence rides a JSON wire body, where Go's encoder HTML-escapes
	// ">" (\u003e) — assert on escape-free fragments of the rendered line.
	if !strings.Contains(joined, "timestampedTranscript") ||
		!strings.Contains(joined, "[00:00:00.000 --") ||
		!strings.Contains(joined, "00:00:00.500] hello") {
		t.Fatal("the word-timestamped transcript never reached the final model as tool evidence")
	}
	if strings.Contains(joined, "fal-ai/wizper") {
		t.Fatal("a fal model id leaked into a local-whisper turn")
	}

	// The timestamped transcript must be persisted as a trc_*.vtt artifact and
	// recorded on the turn as a transcript content entry — evidence keeps only
	// the preview (its temp path must never appear on the wire).
	conversations, err := listConversations(config.Storage)
	if err != nil || len(conversations) != 1 {
		t.Fatalf("listConversations = %v (%d conversations)", err, len(conversations))
	}
	loaded, err := newHistoryStore(config.Storage).loadForAppend(conversations[0].ID, "chat", "a chat", config.Tools.Filesystem.Root)
	if err != nil {
		t.Fatalf("loadForAppend: %v", err)
	}
	turnData, err := os.ReadFile(filepath.Join(loaded.TurnsDir, "turn_000002.json"))
	if err != nil {
		t.Fatalf("ReadFile assistant turn: %v", err)
	}
	var savedTurn HistoryTurn
	if err := json.Unmarshal(turnData, &savedTurn); err != nil {
		t.Fatalf("Unmarshal turn: %v", err)
	}
	var transcriptPath string
	for _, content := range savedTurn.Content {
		if content.Type == "transcript" {
			transcriptPath = content.Path
			break
		}
	}
	if !strings.Contains(transcriptPath, "trc_") || !strings.HasSuffix(transcriptPath, ".vtt") {
		t.Fatalf("transcript entry path = %q, want a trc_<hex>.vtt artifact", transcriptPath)
	}
	artifact, err := os.ReadFile(filepath.Join(loaded.ArtifactsDir, filepath.Base(transcriptPath)))
	if err != nil {
		t.Fatalf("transcript artifact unreadable: %v", err)
	}
	if !strings.HasPrefix(string(artifact), "WEBVTT") || !strings.Contains(string(artifact), "00:00:00.000 --> 00:00:00.500\nhello") {
		t.Fatalf("artifact payload =\n%s", artifact)
	}
	if strings.Contains(joined, "tempPath") {
		t.Fatal("the artifact temp path leaked into model evidence")
	}
	if !strings.Contains(joined, "WebVTT artifact") {
		t.Fatal("the artifact notice never reached the final model as evidence")
	}
}

// TestParseWhisperVTT pins the VTT cue parser: headers are skipped, cue
// settings after the end timestamp are tolerated, and multi-line cue text
// joins with single spaces.
func TestParseWhisperVTT(t *testing.T) {
	vtt := "WEBVTT\n\n" +
		"NOTE this is a comment\n\n" +
		"00:00:00.000 --> 00:00:01.500\nhello\n\n" +
		"00:00:01.500 --> 00:00:03.000 align:start line:0%\nbig\nbeautiful\nworld\n\n"
	chunks := parseWhisperVTT([]byte(vtt))
	if len(chunks) != 2 {
		t.Fatalf("chunks = %+v, want 2", chunks)
	}
	if chunks[0].Start != 0 || chunks[0].End == nil || *chunks[0].End != 1.5 || chunks[0].Text != "hello" {
		t.Errorf("chunk 0 = %+v", chunks[0])
	}
	if chunks[1].Start != 1.5 || chunks[1].End == nil || *chunks[1].End != 3 {
		t.Errorf("chunk 1 timing = %+v", chunks[1])
	}
	if chunks[1].Text != "big beautiful world" {
		t.Errorf("multi-line cue text = %q", chunks[1].Text)
	}
}

// TestParseWhisperOpenAIJSON pins the pip CLI's json parser in both modes:
// words prefers segments[].words, segments falls back to the segment entries,
// and the top-level text rides along as the plain transcript.
func TestParseWhisperOpenAIJSON(t *testing.T) {
	doc := []byte(`{"text":"hello big world","segments":[` +
		`{"start":0,"end":1,"text":"hello big world","words":[` +
		`{"word":"hello","start":0,"end":0.4},{"word":"big","start":0.4,"end":0.7},{"word":"world","start":0.7,"end":1}]},` +
		`{"start":1,"end":2,"text":"second segment"}]}`)

	plain, chunks := parseWhisperOpenAIJSON(doc, true)
	if plain != "hello big world" {
		t.Errorf("plain = %q", plain)
	}
	// Words mode takes per-word entries where the payload has them; a segment
	// without word data (the flag was ignored) still renders at segment level
	// so no text is lost.
	if len(chunks) != 4 || chunks[0].Text != "hello" || chunks[2].Text != "world" || chunks[2].Start != 0.7 {
		t.Fatalf("word chunks = %+v", chunks)
	}
	if chunks[3].Text != "second segment" || chunks[3].Start != 1 {
		t.Fatalf("wordless segment should fall back to segment level: %+v", chunks[3])
	}

	plain, chunks = parseWhisperOpenAIJSON(doc, false)
	if len(chunks) != 2 || chunks[1].Text != "second segment" || chunks[1].Start != 1 || *chunks[1].End != 2 {
		t.Fatalf("segment chunks = %+v", chunks)
	}
	if plain != "hello big world" {
		t.Errorf("plain = %q", plain)
	}
}

// TestFormatTranscriptSeconds pins the shared clock rendering, including the
// rounding guard that keeps fractional milliseconds from producing 1.000.
func TestFormatTranscriptSeconds(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "00:00:00.000"},
		{1.5, "00:00:01.500"},
		{61.25, "00:01:01.250"},
		{3675.005, "01:01:15.005"},
		{59.9995, "00:00:59.999"}, // must not round up into an invalid millisecond field
		{-3, "00:00:00.000"},
	}
	for _, tc := range cases {
		if got := formatTranscriptSeconds(tc.in); got != tc.want {
			t.Errorf("formatTranscriptSeconds(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestTranscribeAudioTimestampsValidation pins the plan-validation rule: the
// timestamps param accepts only "words" and "segments" (or absence).
func TestTranscribeAudioTimestampsValidation(t *testing.T) {
	definition := transcribeAudioToolDefinition(defaultAppConfig())
	for _, value := range []string{"", "words", "segments", "  words  "} {
		call := HarnessToolCall{Name: "transcribe_audio", Timestamps: value}
		if problems := definition.Validate("toolCalls[0]", call); len(problems) != 0 {
			t.Errorf("timestamps %q should validate, got %v", value, problems)
		}
	}
	call := HarnessToolCall{Name: "transcribe_audio", Timestamps: "phrases"}
	problems := definition.Validate("toolCalls[0]", call)
	if len(problems) != 1 || !strings.Contains(problems[0], `timestamps must be "words" or "segments"`) {
		t.Fatalf("problems = %v", problems)
	}
}

// TestRenderTranscriptVTT pins the artifact rendering: header, cue format,
// closed and open-ended chunks, and the dropping of empty-text chunks.
func TestRenderTranscriptVTT(t *testing.T) {
	open := 2.5
	chunks := []transcriptChunk{
		{Start: 0, End: &[]float64{1.5}[0], Text: "hello"},
		{Start: 1.5, End: &open, Text: "  world  "},
		{Start: 2.5, Text: "open-ended"},    // nil end closes at its start
		{Start: 3, End: &open, Text: "   "}, // empty text dropped
	}
	vtt := renderTranscriptVTT(chunks)
	want := "WEBVTT\n\n" +
		"00:00:00.000 --> 00:00:01.500\nhello\n\n" +
		"00:00:01.500 --> 00:00:02.500\nworld\n\n" +
		"00:00:02.500 --> 00:00:02.500\nopen-ended"
	if vtt != want {
		t.Fatalf("vtt =\n%s\nwant\n%s", vtt, want)
	}
}

// TestCapTranscriptPreview pins the evidence preview cap: short renderings
// pass through, long ones keep the first N lines and close with a pointer at
// the artifact.
func TestCapTranscriptPreview(t *testing.T) {
	short := "[00:00:00.000 --> 00:00:01.000] hi"
	if got := capTranscriptPreview(short); got != short {
		t.Fatalf("short preview = %q", got)
	}
	lines := make([]string, transcriptEvidencePreviewLines+25)
	for i := range lines {
		lines[i] = fmt.Sprintf("[00:00:%02d.000 --> 00:00:%02d.000] w%d", i, i+1, i)
	}
	capped := capTranscriptPreview(strings.Join(lines, "\n"))
	if got := strings.Count(capped, "\n"); got != transcriptEvidencePreviewLines {
		t.Fatalf("capped preview has %d lines, want %d + the closing pointer", got, transcriptEvidencePreviewLines)
	}
	if !strings.Contains(capped, "full transcript is in the attached .vtt artifact") {
		t.Fatalf("capped preview missing the artifact pointer:\n%s", capped)
	}
	if strings.Contains(capped, "w"+fmt.Sprint(transcriptEvidencePreviewLines+24)) {
		t.Fatal("capped preview leaked a line beyond the cap")
	}
}

// TestTranscribeAudioOutputArtifact pins the artifact decision in
// transcribeAudioOutput: a timestamped transcript is staged as a temp .vtt
// file, evidence keeps only the capped preview, and the notice points at the
// artifact. A plain transcript produces neither.
func TestTranscribeAudioOutputArtifact(t *testing.T) {
	t.Run("plain transcript stages no artifact", func(t *testing.T) {
		output, summary, err := transcribeAudioOutput(TranscribeAudioRequest{Model: "fal-ai/wizper"}, "fal", GeneratedTranscript{Text: "hello"})
		if err != nil {
			t.Fatalf("transcribeAudioOutput: %v", err)
		}
		if output.Transcripts != nil || output.Timestamps != "" || output.TimestampedTranscript != "" {
			t.Fatalf("plain output = %+v", output)
		}
		if summary != "transcribed audio with fal (fal-ai/wizper)" {
			t.Fatalf("summary = %q", summary)
		}
	})
	t.Run("translate task names the verb", func(t *testing.T) {
		_, summary, err := transcribeAudioOutput(TranscribeAudioRequest{Model: "small", Task: "translate"}, "local whisper", GeneratedTranscript{Text: "hello"})
		if err != nil {
			t.Fatalf("transcribeAudioOutput: %v", err)
		}
		if summary != "translated audio with local whisper (small)" {
			t.Fatalf("summary = %q", summary)
		}
	})
	t.Run("timestamped transcript stages the vtt artifact", func(t *testing.T) {
		end := 0.5
		chunks := []transcriptChunk{{Start: 0, End: &end, Text: "hello"}}
		transcript := GeneratedTranscript{
			Text:            "hello",
			Timestamps:      "words",
			TimestampedText: "[00:00:00.000 --> 00:00:00.500] hello",
			Chunks:          chunks,
		}
		output, _, err := transcribeAudioOutput(TranscribeAudioRequest{Timestamps: "words"}, "local whisper", transcript)
		if err != nil {
			t.Fatalf("transcribeAudioOutput: %v", err)
		}
		if len(output.Transcripts) != 1 || output.Transcripts[0].TempPath == "" {
			t.Fatalf("transcripts = %+v, want one staged temp file", output.Transcripts)
		}
		defer os.Remove(output.Transcripts[0].TempPath)
		data, err := os.ReadFile(output.Transcripts[0].TempPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !strings.HasPrefix(string(data), "WEBVTT") || !strings.Contains(string(data), "00:00:00.000 --> 00:00:00.500\nhello") {
			t.Fatalf("artifact payload =\n%s", data)
		}
		// The short rendering passes through the cap untouched.
		if output.TimestampedTranscript != transcript.TimestampedText {
			t.Fatalf("preview = %q", output.TimestampedTranscript)
		}
		found := false
		for _, notice := range output.Notices {
			if strings.Contains(notice, "WebVTT artifact") {
				found = true
			}
		}
		if !found {
			t.Fatalf("notices = %v, want the artifact pointer", output.Notices)
		}
	})
	t.Run("oversized plain transcript stages the txt artifact", func(t *testing.T) {
		var builder strings.Builder
		for len(builder.String()) <= 2*plainTranscriptArtifactChars {
			builder.WriteString("this meeting drags on and on, and every word of it lands in the transcript. ")
		}
		full := strings.TrimSpace(builder.String())
		transcript := GeneratedTranscript{Text: full}
		output, _, err := transcribeAudioOutput(TranscribeAudioRequest{}, "local whisper", transcript)
		if err != nil {
			t.Fatalf("transcribeAudioOutput: %v", err)
		}
		if len(output.Transcripts) != 1 || output.Transcripts[0].MimeType != "text/plain" {
			t.Fatalf("transcripts = %+v, want one text/plain file", output.Transcripts)
		}
		defer os.Remove(output.Transcripts[0].TempPath)
		data, err := os.ReadFile(output.Transcripts[0].TempPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if string(data) != full {
			t.Fatalf("artifact payload lost or altered the full transcript (%d vs %d bytes)", len(data), len(full))
		}
		// Evidence keeps a capped preview with the artifact pointer — never
		// the whole text.
		if len(output.Transcript) >= plainTranscriptArtifactChars+512 {
			t.Fatalf("evidence transcript was not capped (%d chars)", len(output.Transcript))
		}
		if !strings.Contains(output.Transcript, "full transcript is in the attached .txt artifact") {
			t.Fatalf("capped preview missing the pointer:\n…%s", output.Transcript[len(output.Transcript)-200:])
		}
		found := false
		for _, notice := range output.Notices {
			if strings.Contains(notice, "text artifact") {
				found = true
			}
		}
		if !found {
			t.Fatalf("notices = %v, want the artifact pointer", output.Notices)
		}
	})
	t.Run("timestamped call with oversized plain text stages only the vtt", func(t *testing.T) {
		var builder strings.Builder
		for len(builder.String()) <= plainTranscriptArtifactChars {
			builder.WriteString("word after word after word lands in both renderings. ")
		}
		end := 1.0
		transcript := GeneratedTranscript{
			Text:            strings.TrimSpace(builder.String()),
			Timestamps:      "segments",
			TimestampedText: "[00:00:00.000 --> 00:00:01.000] plenty of segments follow",
			Chunks:          []transcriptChunk{{Start: 0, End: &end, Text: "plenty of segments follow"}},
		}
		output, _, err := transcribeAudioOutput(TranscribeAudioRequest{Timestamps: "segments"}, "fal", transcript)
		if err != nil {
			t.Fatalf("transcribeAudioOutput: %v", err)
		}
		defer os.Remove(output.Transcripts[0].TempPath)
		// One .vtt artifact only — the full plain text rides inside it, so no
		// second .txt file is staged, but the plain Transcript is capped.
		if len(output.Transcripts) != 1 || output.Transcripts[0].MimeType != "text/vtt" {
			t.Fatalf("transcripts = %+v, want exactly the vtt file", output.Transcripts)
		}
		if output.Transcript == transcript.Text {
			t.Fatal("oversized plain text should be capped against the vtt artifact")
		}
		if !strings.Contains(output.Transcript, "attached .vtt artifact") {
			t.Fatalf("capped plain preview should point at the vtt artifact, got: …%s", output.Transcript[len(output.Transcript)-160:])
		}
	})
	t.Run("evidence strips the transcripts slice", func(t *testing.T) {
		result := HarnessToolResult{
			Name:   "transcribe_audio",
			Status: "completed",
			Result: ToolTranscribeResult{
				Transcript:  "hello",
				Timestamps:  "words",
				Transcripts: []ToolTranscriptFile{{TempPath: "/tmp/atelier-transcript-1.vtt"}},
			},
		}
		messages := toolResultMessages([]HarnessToolResult{result})
		if len(messages) != 1 {
			t.Fatalf("messages = %d", len(messages))
		}
		if strings.Contains(messages[0].Content, "tempPath") || strings.Contains(messages[0].Content, "atelier-transcript-1") {
			t.Fatalf("evidence leaked the temp path:\n%s", messages[0].Content)
		}
		if !strings.Contains(messages[0].Content, `"transcript":"hello"`) {
			t.Fatalf("evidence lost the transcript:\n%s", messages[0].Content)
		}
	})
}

// TestTranscriptExtensionForMimeType pins the artifact extension mapping:
// WebVTT keeps .vtt, anything else (plain text) lands as .txt.
func TestTranscriptExtensionForMimeType(t *testing.T) {
	cases := map[string]string{
		"text/vtt":   ".vtt",
		"TEXT/VTT":   ".vtt",
		"text/plain": ".txt",
		"":           ".txt",
	}
	for mimeType, want := range cases {
		if got := transcriptExtensionForMimeType(mimeType); got != want {
			t.Errorf("transcriptExtensionForMimeType(%q) = %q, want %q", mimeType, got, want)
		}
	}
}

// TestCollapseTranscriptLoops pins the decoder-loop collapse behind
// transcribe_audio: a segment-level run of identical cues beyond
// maxIdenticalTranscriptCues collapses to the first occurrence (the plain text
// and the timestamped render follow the surviving chunks), a run under the
// bound survives untouched, non-consecutive repeats are not a loop, word-level
// chunks are never touched, and a plain transcript collapses repeated lines
// under the same bound. Each collapse rides a notice so the reply states it.
func TestCollapseTranscriptLoops(t *testing.T) {
	cue := func(start float64, text string) transcriptChunk {
		end := start + 1.0
		return transcriptChunk{Start: start, End: &end, Text: text}
	}
	t.Run("segment cues over the bound collapse", func(t *testing.T) {
		chunks := []transcriptChunk{cue(0, "real speech"), cue(1, "real speech two")}
		for i := 0; i < 20; i++ {
			chunks = append(chunks, cue(float64(2+i), "It's beautiful, isn't it?"))
		}
		chunks = append(chunks, cue(22, "more real speech"))
		transcript := collapseTranscriptLoops(GeneratedTranscript{Timestamps: "segments", Chunks: chunks})
		if len(transcript.Chunks) != 2+maxIdenticalTranscriptCues+1 {
			t.Fatalf("chunks = %d, want real bookends plus the kept run", len(transcript.Chunks))
		}
		if got := transcript.Chunks[len(transcript.Chunks)-1].Text; got != "more real speech" {
			t.Fatalf("last chunk = %q, want the trailing real cue kept", got)
		}
		if !strings.Contains(transcript.TimestampedText, "more real speech") {
			t.Fatalf("timestamped render %q must follow the surviving chunks", transcript.TimestampedText)
		}
		if got := strings.Count(transcript.Text, "It's beautiful, isn't it?"); got != maxIdenticalTranscriptCues {
			t.Fatalf("plain text carries %d loop cues, want exactly the kept run", got)
		}
		if len(transcript.Notices) != 1 || !strings.Contains(transcript.Notices[0], "decoder loop") {
			t.Fatalf("notices = %v, want the collapse note", transcript.Notices)
		}
	})
	t.Run("runs under the bound and non-consecutive repeats survive", func(t *testing.T) {
		chunks := []transcriptChunk{}
		for i := 0; i < maxIdenticalTranscriptCues; i++ {
			chunks = append(chunks, cue(float64(i), "yes"))
		}
		chunks = append(chunks, cue(10, "other"), cue(11, "yes"))
		transcript := collapseTranscriptLoops(GeneratedTranscript{Timestamps: "segments", Chunks: chunks})
		if len(transcript.Chunks) != len(chunks) {
			t.Fatalf("chunks = %d, want everything kept under the bound", len(transcript.Chunks))
		}
		if len(transcript.Notices) != 0 {
			t.Fatalf("notices = %v, want none", transcript.Notices)
		}
	})
	t.Run("word-level chunks are never touched", func(t *testing.T) {
		chunks := []transcriptChunk{}
		for i := 0; i < maxIdenticalTranscriptCues+5; i++ {
			chunks = append(chunks, cue(float64(i)*0.3, "no"))
		}
		transcript := collapseTranscriptLoops(GeneratedTranscript{Timestamps: "words", Chunks: chunks})
		if len(transcript.Chunks) != len(chunks) {
			t.Fatalf("word-level chunks = %d, want untouched", len(transcript.Chunks))
		}
	})
	t.Run("plain transcript lines collapse", func(t *testing.T) {
		lines := []string{"intro", "It's beautiful, isn't it?"}
		for i := 0; i < 30; i++ {
			lines = append(lines, "It's beautiful, isn't it?")
		}
		lines = append(lines, "outro")
		transcript := collapseTranscriptLoops(GeneratedTranscript{Text: strings.Join(lines, "\n")})
		if got := strings.Count(transcript.Text, "It's beautiful, isn't it?"); got != maxIdenticalTranscriptCues {
			t.Fatalf("loop line count = %d, want %d", got, maxIdenticalTranscriptCues)
		}
		if !strings.HasPrefix(transcript.Text, "intro\n") || !strings.HasSuffix(transcript.Text, "\noutro") {
			t.Fatalf("text = %q, want bookends kept", transcript.Text)
		}
		if len(transcript.Notices) != 1 || !strings.Contains(transcript.Notices[0], "collapsed") {
			t.Fatalf("notices = %v, want the collapse note", transcript.Notices)
		}
	})
	t.Run("clean transcripts pass through untouched", func(t *testing.T) {
		transcript := GeneratedTranscript{Timestamps: "segments", Chunks: []transcriptChunk{cue(0, "a"), cue(1, "b")}, Text: "a b"}
		if got := collapseTranscriptLoops(transcript); len(got.Chunks) != 2 || got.Text != "a b" || len(got.Notices) != 0 {
			t.Fatalf("clean transcript changed: %+v", got)
		}
	})
}

// TestTranscribeAudioOutputCollapsesLoop pins the executor-side wiring: a loop
// handed to transcribeAudioOutput comes out collapsed — the staged .vtt
// artifact carries the bound, not the 471, and the notice rides the result.
func TestTranscribeAudioOutputCollapsesLoop(t *testing.T) {
	cue := func(start float64, text string) transcriptChunk {
		end := start + 1.0
		return transcriptChunk{Start: start, End: &end, Text: text}
	}
	chunks := []transcriptChunk{cue(0, "real speech")}
	for i := 0; i < 40; i++ {
		chunks = append(chunks, cue(float64(1+i), "It's beautiful, isn't it?"))
	}
	transcript := GeneratedTranscript{
		Text:            joinTranscriptChunkText(chunks),
		Timestamps:      "segments",
		TimestampedText: renderTimestampedChunks(chunks),
		Chunks:          chunks,
	}
	output, _, err := transcribeAudioOutput(TranscribeAudioRequest{}, "local whisper", transcript)
	if err != nil {
		t.Fatalf("transcribeAudioOutput: %v", err)
	}
	loopInText := strings.Count(output.Transcript, "It's beautiful, isn't it?")
	if loopInText > maxIdenticalTranscriptCues {
		t.Fatalf("evidence preview carries %d loop cues, want at most the kept run", loopInText)
	}
	found := false
	for _, notice := range output.Notices {
		if strings.Contains(notice, "decoder loop") {
			found = true
		}
	}
	if !found {
		t.Fatalf("notices = %v, want the collapse note", output.Notices)
	}
	if len(output.Transcripts) == 1 {
		raw, err := os.ReadFile(output.Transcripts[0].TempPath)
		if err != nil {
			t.Fatalf("staged vtt: %v", err)
		}
		if got := strings.Count(string(raw), "It's beautiful, isn't it?"); got > maxIdenticalTranscriptCues {
			t.Fatalf("staged vtt carries %d loop cues, want the bound", got)
		}
	}
}

// ffmpegChunkScript fakes ffmpeg for the chunking path: the segment pass's
// output pattern (chunk-%03d.wav) produces two chunk copies of the input; the
// plain transcode pass (a plain .wav output) is the cp of
// ffmpegTranscodeScript. Every invocation records its args beside the output.
const ffmpegChunkScript = `#!/bin/sh
prev=""
input=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then input="$a"; fi
  prev="$a"
done
for a in "$@"; do out="$a"; done
printf 'FFMPEG-TOKEN %s' "$*" > "$out.args"
case "$out" in
  *%03d.wav)
    first="${out//%03d/000}"
    second="${out//%03d/001}"
    cp "$input" "$first"
    cp "$input" "$second"
    ;;
  *)
    cp "$input" "$out"
    ;;
esac
`

// TestWhisperSegmentArgs pins the segment cut: fixed-length chunks via the
// segment muxer, stream-copied (PCM needs no re-encode), zero-padded pattern.
func TestWhisperSegmentArgs(t *testing.T) {
	args := whisperSegmentArgs("/tmp/in.wav", "/tmp/chunks", 300)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-y", "-i /tmp/in.wav", "-f segment", "-segment_time 300", "-c copy", "chunk-%03d.wav"} {
		if !strings.Contains(joined, want) {
			t.Errorf("segment args %q missing %q", joined, want)
		}
	}
}

// TestOffsetTranscriptChunks pins the stitch math: starts and ends shift by
// the chunk's timeline offset, and the shifted End pointer is chunk-owned (no
// shared mutable end times across chunks).
func TestOffsetTranscriptChunks(t *testing.T) {
	end := 2.0
	shifted := offsetTranscriptChunks([]transcriptChunk{
		{Start: 0, End: &end, Text: "hello"},
		{Start: 2.5, Text: "open"},
	}, 120)
	if shifted[0].Start != 120 || shifted[0].End == nil || *shifted[0].End != 122 {
		t.Fatalf("timed chunk = %+v, want start 120 end 122", shifted[0])
	}
	if end != 2.0 {
		t.Fatalf("original end mutated to %v", end)
	}
	if shifted[1].Start != 122.5 || shifted[1].End != nil {
		t.Fatalf("open chunk = %+v, want start 122.5 with no end", shifted[1])
	}
}

// TestWhisperCPPChunksLongClips pins the long-clip chunking path: a clip
// measuring past the configured chunk size is transcoded to 16 kHz mono, cut
// into exactly-sized segments by one ffmpeg pass, transcribed chunk by chunk
// with the same flags, and stitched back with offset timestamps — chunk 1's
// cues land a full chunk length after chunk 0's. The chunk dir and transcode
// temp die with the call, the notice names the chunking, and the recorded
// argv is the first chunk's invocation.
func TestWhisperCPPChunksLongClips(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WHISPER_MODEL", "")
	withRealLocalLookup(t)
	dir := t.TempDir()

	longWAV := func() string {
		return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(mediasnifftest.WAV(488000)) // 61 s at 8 kHz
	}
	newConfig := func(ffmpegScript string) AppConfig {
		config := defaultAppConfig()
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp"), "whisper-cli", cppWhisperScript)
		config.Providers.Local.FFmpeg.Binary = writeFakeWhisper(t, filepath.Join(dir, "ff"), "ffmpeg", ffmpegScript)
		config.Providers.Local.Whisper.VADModel = "/models/ggml-silero-v6.2.0.bin"
		config.Providers.Local.Whisper.ChunkMinutes = 1
		return config
	}

	chunkTempDirs := func() int {
		matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "atelier-whisper-chunks-*"))
		return len(matches)
	}

	t.Run("61-second clip transcribes in two 1-minute chunks", func(t *testing.T) {
		before := chunkTempDirs()
		transcript, argv, err := runLocalWhisperTranscription(context.Background(), newConfig(ffmpegChunkScript), TranscribeAudioRequest{Audio: longWAV(), Timestamps: "segments", Task: "translate", Language: "it"})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if after := chunkTempDirs(); after != before {
			t.Fatalf("chunk temp dirs leaked: %d before, %d after", before, after)
		}
		if len(transcript.Chunks) != 4 {
			t.Fatalf("chunks = %d, want two cues per chunk", len(transcript.Chunks))
		}
		// Chunk 0's cues ride their parsed times; chunk 1's shift a full chunk.
		if transcript.Chunks[2].Start != 60 || transcript.Chunks[2].End == nil || *transcript.Chunks[2].End != 61 {
			t.Fatalf("chunk 1's first cue = %+v, want 60–61", transcript.Chunks[2])
		}
		if !strings.Contains(transcript.TimestampedText, "[00:01:00.000 --> 00:01:01.000] hello") {
			t.Fatalf("timestamped render missing the offset cue: %q", transcript.TimestampedText)
		}
		found := false
		for _, notice := range transcript.Notices {
			if strings.Contains(notice, "2 chunks") {
				found = true
			}
		}
		if !found {
			t.Fatalf("notices = %v, want the chunking note", transcript.Notices)
		}
		if len(argv) == 0 || filepath.Base(argv[0]) != "whisper-cli" {
			t.Fatalf("argv = %v, want the resolved whisper-cli first", argv)
		}
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, "-f ") || !strings.Contains(joined, "chunk-000.wav") {
			t.Fatalf("argv %q must name the first chunk as the whisper input", joined)
		}
		if !strings.Contains(joined, "--vad --vad-model /models/ggml-silero-v6.2.0.bin") {
			t.Errorf("argv %q lost the VAD flags on the chunk path", joined)
		}
	})

	t.Run("plain mode stitches chunk texts", func(t *testing.T) {
		transcript, _, err := runLocalWhisperTranscription(context.Background(), newConfig(ffmpegChunkScript), TranscribeAudioRequest{Audio: longWAV()})
		if err != nil {
			t.Fatalf("runLocalWhisperTranscription: %v", err)
		}
		if transcript.Timestamps != "" || len(transcript.Chunks) != 0 {
			t.Fatalf("plain transcript = %+v, want text only", transcript)
		}
		lines := strings.Split(transcript.Text, "\n")
		if len(lines) != 2 {
			t.Fatalf("plain text lines = %d, want one per chunk", len(lines))
		}
	})

	t.Run("failed chunk is skipped under a notice", func(t *testing.T) {
		config := newConfig(ffmpegChunkScript)
		config.Providers.Local.Whisper.Binary = writeFakeWhisper(t, filepath.Join(dir, "cpp-flaky"), "whisper-cli", `#!/bin/sh
case "$*" in
  *chunk-001.wav*) echo 'chunk boom' >&2; exit 1 ;;
esac
`+cppWhisperScript)
		transcript, _, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: longWAV(), Timestamps: "segments"})
		if err != nil {
			t.Fatalf("a failed chunk must not fail the transcription: %v", err)
		}
		if len(transcript.Chunks) != 2 {
			t.Fatalf("chunks = %d, want only chunk 0's cues", len(transcript.Chunks))
		}
		found := false
		for _, notice := range transcript.Notices {
			if strings.Contains(notice, "Chunk 1") && strings.Contains(notice, "gap") {
				found = true
			}
		}
		if !found {
			t.Fatalf("notices = %v, want the skipped-chunk note", transcript.Notices)
		}
	})

	t.Run("conditions that cannot hold run the single pass", func(t *testing.T) {
		// A clip under the chunk size, a zero chunk size, an unmeasurable
		// payload, and a broken ffmpeg all fall back to today's single pass.
		singlePass := func(config AppConfig, audio string) string {
			_, argv, err := runLocalWhisperTranscription(context.Background(), config, TranscribeAudioRequest{Audio: audio, Timestamps: "segments"})
			if err != nil {
				t.Fatalf("runLocalWhisperTranscription: %v", err)
			}
			return strings.Join(argv, " ")
		}
		short := newConfig(ffmpegChunkScript)
		if joined := singlePass(short, wavDataURL()); strings.Contains(joined, "chunk-000.wav") {
			t.Fatalf("short clip took the chunk path: %q", joined)
		}
		off := newConfig(ffmpegChunkScript)
		off.Providers.Local.Whisper.ChunkMinutes = 0
		if joined := singlePass(off, longWAV()); strings.Contains(joined, "chunk-000.wav") {
			t.Fatalf("chunk size 0 took the chunk path: %q", joined)
		}
		broken := newConfig("#!/bin/sh\necho 'segment boom' >&2\nexit 1\n")
		if joined := singlePass(broken, longWAV()); strings.Contains(joined, "chunk-000.wav") {
			t.Fatalf("a broken ffmpeg took the chunk path: %q", joined)
		}
	})
}

// TestMergeAppConfigClampsWhisperChunkMinutes pins the normalization: a
// negative or nonsense-large chunk size disables chunking rather than
// poisoning every transcription.
func TestMergeAppConfigClampsWhisperChunkMinutes(t *testing.T) {
	if got := mergeAppConfig(AppConfig{Providers: ConfigProviders{Local: ConfigLocalProviders{Whisper: ConfigLocalWhisper{ChunkMinutes: -5}}}}).Providers.Local.Whisper.ChunkMinutes; got != 0 {
		t.Fatalf("negative chunk minutes = %d, want 0", got)
	}
	if got := mergeAppConfig(AppConfig{Providers: ConfigProviders{Local: ConfigLocalProviders{Whisper: ConfigLocalWhisper{ChunkMinutes: 999}}}}).Providers.Local.Whisper.ChunkMinutes; got != 0 {
		t.Fatalf("nonsense chunk minutes = %d, want 0", got)
	}
	if got := mergeAppConfig(AppConfig{Providers: ConfigProviders{Local: ConfigLocalProviders{Whisper: ConfigLocalWhisper{ChunkMinutes: 5}}}}).Providers.Local.Whisper.ChunkMinutes; got != 5 {
		t.Fatalf("5 chunk minutes = %d, want 5", got)
	}
}

// A cancelled call must end when the tool's process is gone — not when every
// process that process started has exited too. The tool's output pipes stay
// open in the hands of an orphaned child, and a reader that waits for EOF
// waits for it: a composition preview replaced mid-render stayed "running"
// for the length of the fake ffmpeg's sleep (TestCompositionRenderReplace),
// and a real launcher — epubcheck's script starting a JVM, a wrapped ffmpeg
// — strands the caller the same way. So cancellation stops the whole tree.
func TestRunLocalMediaCLICancelStopsTheProcessTree(t *testing.T) {
	dir := t.TempDir()
	// A child that outlives this script when only the script is killed. It
	// counts while it lives, so the test can tell it is gone without
	// depending on who reaps it — and it stops after about twenty seconds, so
	// a runner that never cut it short fails the test instead of hanging it.
	// The script then waits: exec keeps its pid on the waiting process, as a
	// launcher would.
	beat := filepath.Join(dir, "beat")
	script := filepath.Join(dir, "fake-tool")
	body := fmt.Sprintf(`#!/bin/sh
i=0
while [ $i -lt 200 ]; do i=$((i+1)); echo $i > %q; sleep 0.1; done &
exec sleep 20
`, beat)
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatalf("write the fake tool: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat(beat); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	count := func() string {
		raw, err := os.ReadFile(beat)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(raw))
	}

	started := time.Now()
	_, _, err := runLocalMediaCLI(ctx, resolvedLocalBinary{path: script}, "fake-tool", time.Minute, nil)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("a cancelled call returned no error")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("the cancelled call returned after %s — it waited for a process the tool had started", elapsed)
	}
	// The child died with the call rather than being left behind: a live one
	// keeps counting.
	before := count()
	if before == "" {
		t.Fatal("the fake tool never started its child")
	}
	time.Sleep(400 * time.Millisecond)
	if after := count(); after != before {
		t.Fatalf("the tool's child outlived the cancelled call — its count rose from %s to %s", before, after)
	}
}

// TestMeasureAudioSlots covers the attachment note's measurement — the number
// a stated amount is added to: a data-URL clip takes the pure-Go sniff, a
// path-backed clip is probed with ffprobe where one is configured and sniffed
// otherwise, and an unreadable clip stays zero so its note stays a bare count.
func TestMeasureAudioSlots(t *testing.T) {
	wav := mediasnifftest.WAV(16000) // two seconds at the fixture's 8 kHz byte rate
	dataURL := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wav)
	artifact := filepath.Join(t.TempDir(), "aud_test.wav")
	if err := os.WriteFile(artifact, wav, 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}

	// No working ffprobe: both readable slots fall to the sniff.
	sniffed, _ := ffmpegTestConfig(t, fakeFFmpegScript, fakeFFprobeFailScript)
	got := measureAudioSlots(context.Background(), sniffed, []string{dataURL, "/atelier-artifact" + artifact, "data:audio/mpeg;base64,Tk9ULUFVRElP"})
	if len(got) != 3 || got[0] != 2 || got[1] != 2 || got[2] != 0 {
		t.Fatalf("sniffed lengths = %v, want [2 2 0]", got)
	}

	// A configured ffprobe answers for the path-backed slot, as it will for
	// the executor — so the note and the tool's summary agree.
	probed, _ := ffmpegTestConfig(t, fakeFFmpegScript, fakeFFprobeAudioScript) // reports 30s
	got = measureAudioSlots(context.Background(), probed, []string{"/atelier-artifact" + artifact})
	if len(got) != 1 || got[0] != 30 {
		t.Fatalf("probed lengths = %v, want the ffprobe answer [30]", got)
	}

	if got := measureAudioSlots(context.Background(), probed, nil); len(got) != 0 {
		t.Fatalf("no slots measured = %v, want nothing to measure", got)
	}
}
