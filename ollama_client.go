package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"atelier/internal/mediasniff"
)

type OllamaClient struct {
	httpClient *http.Client
	baseURL    string
}

// ChatCompletionResult is the shared non-streaming completion shape for every
// provider. EvalTokens is the completion-side count (Ollama eval_count,
// OpenRouter usage.completion_tokens); PromptTokens is the prompt-side count
// (prompt_eval_count / usage.prompt_tokens), zero when unreported.
// CostMicros is the server-billed cost in USD millionths when the provider
// reports one (OpenRouter's usage.cost); zero otherwise.
type ChatCompletionResult struct {
	Model        string
	Content      string
	Thinking     string
	Reason       string
	EvalTokens   int
	PromptTokens int
	CostMicros   int64
	ToolCalls    []ToolCall
}

func newOllamaClient(httpClient *http.Client, baseURL string) OllamaClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return OllamaClient{httpClient: httpClient, baseURL: strings.TrimRight(baseURL, "/")}
}

func (client OllamaClient) Check(ctx context.Context) OllamaStatus {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.endpoint("/api/version"), nil)
	if err != nil {
		return OllamaStatus{Online: false, BaseURL: client.baseURL, Error: err.Error()}
	}

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return OllamaStatus{Online: false, BaseURL: client.baseURL, Error: err.Error()}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return OllamaStatus{Online: false, BaseURL: client.baseURL, Error: fmt.Sprintf("Ollama returned %s", resp.Status)}
	}

	var payload struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return OllamaStatus{Online: false, BaseURL: client.baseURL, Error: err.Error()}
	}
	return OllamaStatus{Online: true, Version: payload.Version, BaseURL: client.baseURL}
}

func (client OllamaClient) ListModels(ctx context.Context) ([]OllamaModel, error) {
	resp, err := client.getJSON(ctx, "/api/tags")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var tags ollamaTagsResponse
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return nil, err
	}

	models := make([]OllamaModel, 0, len(tags.Models))
	for _, model := range tags.Models {
		item := OllamaModel{
			Name:       model.Name,
			ModifiedAt: model.ModifiedAt,
			Size:       model.Size,
			Family:     model.Details.Family,
			Parameter:  model.Details.ParameterSize,
		}
		client.enrichModelCapabilities(ctx, &item)
		models = append(models, item)
	}
	return models, nil
}

func (client OllamaClient) enrichModelCapabilities(ctx context.Context, model *OllamaModel) {
	if model == nil || strings.TrimSpace(model.Name) == "" {
		return
	}
	show, err := client.ShowModel(ctx, model.Name)
	if err != nil {
		model.ImageGeneration = likelyImageGenerationModelName(model.Name)
		return
	}

	if len(show.Capabilities) > 0 {
		model.Capabilities = show.Capabilities
	}
	if model.Family == "" {
		model.Family = show.Details.Family
	}
	if model.Parameter == "" {
		model.Parameter = show.Details.ParameterSize
	}
	model.ImageGeneration = show.SupportsImageGeneration(model.Name)
	model.SpeechGeneration = hasSpeechCapability(show.Capabilities)
}

// hasSpeechCapability reports whether a model advertises Ollama's "speech"
// capability — a text-to-speech model served through the OpenAI-compatible
// /v1/audio/speech endpoint (phonon and friends). Chat models report
// "completion", image models "image", so the token cleanly partitions the
// catalog the way the image filter's tokens do.
func hasSpeechCapability(capabilities []string) bool {
	for _, capability := range capabilities {
		if strings.ToLower(strings.TrimSpace(capability)) == "speech" {
			return true
		}
	}
	return false
}

func (client OllamaClient) ShowModel(ctx context.Context, name string) (ollamaShowResponse, error) {
	body := map[string]any{"model": name}
	resp, err := client.postJSON(ctx, "/api/show", body)
	if err != nil {
		return ollamaShowResponse{}, err
	}
	defer resp.Body.Close()

	var show ollamaShowResponse
	if err := json.NewDecoder(resp.Body).Decode(&show); err != nil {
		return ollamaShowResponse{}, err
	}
	return show, nil
}

func (show ollamaShowResponse) SupportsImageGeneration(modelName string) bool {
	return hasImageGenerationCapability(show.Capabilities) ||
		hasImageGenerationModelInfo(show.ModelInfo) ||
		likelyImageGenerationModelName(modelName)
}

func hasImageGenerationCapability(capabilities []string) bool {
	for _, capability := range capabilities {
		normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(capability), "_", "-"))
		if normalized == "image-generation" || normalized == "images" || normalized == "image" {
			return true
		}
		if strings.Contains(normalized, "image") && strings.Contains(normalized, "generation") {
			return true
		}
	}
	return false
}

// hasToolsCapability reports whether a model advertises Ollama's native
// function-calling capability. Tool-capable models (Qwen2.5, Llama 3.1, etc.)
// list "tools" in /api/show's capabilities array.
func hasToolsCapability(capabilities []string) bool {
	for _, capability := range capabilities {
		normalized := strings.ToLower(strings.TrimSpace(capability))
		if normalized == "tools" || normalized == "tool" {
			return true
		}
	}
	return false
}

// SupportsVision reports whether the model advertises Ollama's "vision"
// capability — it accepts image input in chat messages. A text-only model
// (e.g. gemma4 on an MLX runtime) rejects an image-bearing message with 400
// "this model does not support image input" rather than ignoring the bytes, so
// callers must strip images before sending (see stripUnsupportedMedia).
func (show ollamaShowResponse) SupportsVision() bool {
	for _, capability := range show.Capabilities {
		if strings.ToLower(strings.TrimSpace(capability)) == "vision" {
			return true
		}
	}
	return false
}

func hasImageGenerationModelInfo(modelInfo map[string]any) bool {
	for key, value := range modelInfo {
		text := strings.ToLower(key + " " + fmt.Sprint(value))
		if strings.Contains(text, "diffusion") || strings.Contains(text, "text-to-image") ||
			strings.Contains(text, "image-generation") || strings.Contains(text, "image_generation") ||
			strings.Contains(text, "unet") {
			return true
		}
	}
	return false
}

func likelyImageGenerationModelName(name string) bool {
	normalized := strings.ToLower(name)
	imageModelHints := []string{
		"flux",
		"z-image",
		"qwen-image",
		"stable-diffusion",
		"sdxl",
		"diffusion",
		"imagen",
		"sana",
		"hidream",
	}
	for _, hint := range imageModelHints {
		if strings.Contains(normalized, hint) {
			return true
		}
	}
	return false
}

// sanitizeOllamaImages returns a copy of messages with each image normalized for
// Ollama's chat API: a data: URL wrapper is stripped and any value that is not
// valid base64 — a hydrated /atelier-artifact/ history URL, a file path, an http
// URL — is dropped. Ollama rejects the entire request with 400 "illegal base64
// data" if a single image is malformed, so this guards every chat turn.
func sanitizeOllamaImages(messages []ChatMessage) []ChatMessage {
	cleaned := make([]ChatMessage, len(messages))
	for i, message := range messages {
		if len(message.Images) == 0 {
			cleaned[i] = message
			continue
		}
		images := make([]string, 0, len(message.Images))
		for _, image := range message.Images {
			if normalized := normalizeOllamaImage(image); normalized != "" {
				images = append(images, normalized)
			}
		}
		message.Images = images
		cleaned[i] = message
	}
	return cleaned
}

// sanitizeOllamaSourceImages strips data: URL wrappers from an
// ImageGenerateRequest's source images: /api/generate expects bare base64
// (the same wire shape as chat messages), while the harness's AttachedImages
// slots carry data URLs — fresh attachments are normalized to that form
// (normalizeAttachedImage) and history-fallback artifacts are re-read as data
// URLs (readArtifactAsDataURL). Malformed entries drop rather than poisoning
// the request.
func sanitizeOllamaSourceImages(images []string) []string {
	cleaned := make([]string, 0, len(images))
	for _, image := range images {
		if normalized := normalizeOllamaImage(image); normalized != "" {
			cleaned = append(cleaned, normalized)
		}
	}
	return cleaned
}

// normalizeOllamaImage returns the bare base64 payload Ollama's chat API
// expects: it strips a data: URL wrapper and validates the remainder decodes,
// dropping anything else. This is deliberately distinct from the broad
// normalizeImagePayload (app.go), which accepts URLs, markdown, and bare
// base64 to harvest images from provider results; this Ollama adapter helper
// only produces Ollama's required wire shape. Ollama rejects the whole request
// with 400 "illegal base64 data" if a single image is malformed.
func normalizeOllamaImage(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return ""
	}
	if strings.HasPrefix(image, "data:") {
		comma := strings.Index(image, ",")
		if comma < 0 {
			return ""
		}
		image = image[comma+1:]
	}
	if _, err := base64.StdEncoding.DecodeString(image); err != nil {
		return ""
	}
	return image
}

func (client OllamaClient) OpenChatStream(ctx context.Context, req ChatRequest) (*http.Response, error) {
	messages := sanitizeOllamaImages(req.Messages)
	body := map[string]any{
		"model":    req.Model,
		"messages": messages,
		"stream":   true,
	}
	if req.System != "" {
		body["messages"] = append([]ChatMessage{{Role: "system", Content: req.System}}, messages...)
	}
	if req.Think != nil {
		body["think"] = req.Think
	}
	if req.Options != nil {
		body["options"] = req.Options
	}
	if req.Format != nil {
		body["format"] = req.Format
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	return client.postJSON(ctx, "/api/chat", body)
}

func (client OllamaClient) CompleteChat(ctx context.Context, req ChatRequest) (ChatCompletionResult, error) {
	messages := sanitizeOllamaImages(req.Messages)
	body := map[string]any{
		"model":    req.Model,
		"messages": messages,
		"stream":   false,
	}
	if req.System != "" {
		body["messages"] = append([]ChatMessage{{Role: "system", Content: req.System}}, messages...)
	}
	if req.Think != nil {
		body["think"] = req.Think
	}
	if req.Options != nil {
		body["options"] = req.Options
	}
	if req.Format != nil {
		body["format"] = req.Format
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}

	resp, err := client.postJSON(ctx, "/api/chat", body)
	if err != nil {
		return ChatCompletionResult{}, err
	}
	defer resp.Body.Close()

	var payload ollamaChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ChatCompletionResult{}, err
	}
	if payload.Error != "" {
		return ChatCompletionResult{}, errors.New(payload.Error)
	}
	content := payload.Message.Content
	if strings.TrimSpace(content) == "" {
		content = payload.Response
	}
	return ChatCompletionResult{
		Model:        payload.Model,
		Content:      content,
		Thinking:     payload.Message.Thinking,
		Reason:       payload.DoneReason,
		EvalTokens:   payload.EvalCount,
		PromptTokens: payload.PromptEvalCount,
		ToolCalls:    payload.Message.ToolCalls,
	}, nil
}

func (client OllamaClient) GenerateImage(ctx context.Context, req ImageGenerateRequest) (ollamaGenerateResponse, []byte, error) {
	body := map[string]any{
		"model":  req.Model,
		"prompt": req.Prompt,
		"stream": false,
	}
	if req.Width > 0 {
		body["width"] = req.Width
	}
	if req.Height > 0 {
		body["height"] = req.Height
	}
	if req.Steps > 0 {
		body["steps"] = req.Steps
	}
	if len(req.Images) > 0 {
		body["images"] = sanitizeOllamaSourceImages(req.Images)
	}

	resp, err := client.postJSON(ctx, "/api/generate", body)
	if err != nil {
		return ollamaGenerateResponse{}, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return ollamaGenerateResponse{}, nil, err
	}

	var payload ollamaGenerateResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ollamaGenerateResponse{}, nil, err
	}
	if payload.Error != "" {
		return ollamaGenerateResponse{}, nil, errors.New(payload.Error)
	}
	return payload, raw, nil
}

// GenerateSpeech renders text to speech through Ollama's OpenAI-compatible
// /v1/audio/speech endpoint — the transport behind generate_speech when
// Models.SpeechProvider is "ollama". Unlike /api/generate this is a plain
// synchronous call that streams binary audio: a 24 kHz mono 16-bit PCM WAV
// whose RIFF and data-chunk sizes are 0xFFFFFFFF streaming placeholders
// (the encoder cannot know the length up front), so the buffered bytes get
// their header rewritten before returning (mediasniff.FixStreamingWAVHeader) — every
// downstream reader, strict or lenient, then sees honest sizes. Only wav and
// pcm are offered by the server, and wav is the one with a container. An
// empty voice leaves the model's default; the server matches names
// case-insensitively and an unknown one fails listing the valid catalog, so
// the error is relayed verbatim for the planner to retry against.
func (client OllamaClient) GenerateSpeech(ctx context.Context, model, voice, input string) (GeneratedAudio, error) {
	body := map[string]any{
		"model":           model,
		"input":           input,
		"response_format": "wav",
	}
	if voice = strings.TrimSpace(voice); voice != "" {
		body["voice"] = voice
	}
	data, err := json.Marshal(body)
	if err != nil {
		return GeneratedAudio{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint("/v1/audio/speech"), bytes.NewReader(data))
	if err != nil {
		return GeneratedAudio{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.httpClient.Do(httpReq)
	if err != nil {
		return GeneratedAudio{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusNotFound {
			// A pre-speech Ollama has no /v1/audio/speech route at all.
			return GeneratedAudio{}, fmt.Errorf("ollama speech returned %s: the speech endpoint needs Ollama 0.40.11 or newer (%s)", resp.Status, openAIErrorMessage(raw))
		}
		return GeneratedAudio{}, fmt.Errorf("ollama speech returned %s: %s", resp.Status, openAIErrorMessage(raw))
	}
	audio, err := io.ReadAll(resp.Body)
	if err != nil {
		return GeneratedAudio{}, err
	}
	if len(audio) == 0 {
		return GeneratedAudio{}, errors.New("ollama speech returned no audio data")
	}
	if len(audio) < 12 || !bytes.Equal(audio[:4], []byte("RIFF")) || !bytes.Equal(audio[8:12], []byte("WAVE")) {
		return GeneratedAudio{}, fmt.Errorf("ollama speech returned %s instead of WAV audio", firstNonEmpty([]string{resp.Header.Get("Content-Type"), "an unrecognized payload"}))
	}
	return GeneratedAudio{Data: mediasniff.FixStreamingWAVHeader(audio), MimeType: "audio/wav"}, nil
}

// ollamaVoiceListProbe is the voice list_voices asks a server for when its
// /api/show carries no voices field: an unknown name fails before any speech
// is synthesized, and the error lists the model's catalog.
const ollamaVoiceListProbe = "__atelier_list_voices__"

// ListSpeechVoices returns the voice names a local speech model accepts. The
// model's /api/show manifest publishes them (Ollama 0.40.19+); a server
// without the field is probed instead — the same unknown-voice error the
// speech contract already relies on for a retry, read as a catalog.
func (client OllamaClient) ListSpeechVoices(ctx context.Context, model string) ([]string, error) {
	show, err := client.ShowModel(ctx, model)
	if err != nil {
		return nil, err
	}
	if len(show.Voices) > 0 {
		return show.Voices, nil
	}
	_, err = client.GenerateSpeech(ctx, model, ollamaVoiceListProbe, "voice list")
	if err == nil {
		return nil, fmt.Errorf("ollama speech model %q publishes no voice list", model)
	}
	if voices := voicesFromSpeechError(err.Error()); len(voices) > 0 {
		return voices, nil
	}
	return nil, fmt.Errorf("ollama speech model %q publishes no voice list: %w", model, err)
}

// voicesFromSpeechError reads the catalog out of the speech endpoint's
// unknown-voice error — `voice "Nope" not found; available voices: Zoey` —
// and returns nil for any other message.
func voicesFromSpeechError(message string) []string {
	const marker = "available voices:"
	idx := strings.Index(strings.ToLower(message), marker)
	if idx < 0 {
		return nil
	}
	var voices []string
	for _, name := range strings.Split(message[idx+len(marker):], ",") {
		if name = strings.TrimSpace(name); name != "" {
			voices = append(voices, name)
		}
	}
	return voices
}

// openAIErrorMessage pulls the human-readable message out of an OpenAI-shaped
// error body ({"error":{"message":…}}), tolerating Ollama's native
// {"error":"…"} string shape; anything else comes back trimmed verbatim.
func openAIErrorMessage(raw []byte) string {
	var shaped struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &shaped); err == nil && strings.TrimSpace(shaped.Error.Message) != "" {
		return strings.TrimSpace(shaped.Error.Message)
	}
	var plain struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &plain); err == nil && strings.TrimSpace(plain.Error) != "" {
		return strings.TrimSpace(plain.Error)
	}
	return strings.TrimSpace(string(raw))
}

func (client OllamaClient) getJSON(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.endpoint(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("ollama returned %s: %s", resp.Status, strings.TrimSpace(string(message)))
	}
	return resp, nil
}

func (client OllamaClient) postJSON(ctx context.Context, path string, body map[string]any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint(path), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := client.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("ollama returned %s: %s", resp.Status, strings.TrimSpace(string(message)))
	}
	return resp, nil
}

func (client OllamaClient) endpoint(path string) string {
	return client.baseURL + path
}
