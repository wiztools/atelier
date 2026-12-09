package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestOpenRouterClientListModels(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/v1/models" {
				t.Fatalf("path = %q, want /api/v1/models", req.URL.Path)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer sk-or-test" {
				t.Fatalf("Authorization header = %q, want Bearer sk-or-test", got)
			}
			body := `{"data":[{"id":"anthropic/claude-3.5-sonnet","name":"Claude 3.5 Sonnet","context_length":200000}]}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")

	models, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels returned error: %v", err)
	}
	if len(models) != 1 || models[0].ID != "anthropic/claude-3.5-sonnet" || models[0].ContextLen != 200000 {
		t.Fatalf("models = %+v, want one anthropic/claude-3.5-sonnet entry with context 200000", models)
	}
}

// TestOpenRouterClientVerifyKeySucceeds pins that the key check pings the
// authenticated /key endpoint — NOT the public /models list, which returns 200
// even for an invalid key and therefore proves nothing about the key.
func TestOpenRouterClientVerifyKeySucceeds(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != "/api/v1/key" {
				t.Fatalf("VerifyKey should GET /api/v1/key, got %s %s", req.Method, req.URL.Path)
			}
			if got := req.Header.Get("Authorization"); got != "Bearer sk-or-test" {
				t.Fatalf("Authorization header = %q, want Bearer sk-or-test", got)
			}
			body := `{"data":{"label":"atelier","usage":0.01}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")
	if err := client.VerifyKey(context.Background()); err != nil {
		t.Fatalf("VerifyKey returned error: %v", err)
	}
}

func TestOpenRouterClientVerifyKeyRejectsInvalidKey(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid API key"}}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}),
	}, "sk-or-test")
	err := client.VerifyKey(context.Background())
	if err == nil {
		t.Fatal("expected an authentication error, got nil")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("expected auth-failed message, got %q", err.Error())
	}
}

// TestOpenRouterListModelsParsesCapabilities verifies the model list derives
// capability flags from architecture.input_modalities and supported_parameters,
// so the harness can decide whether to forward audio/video and whether the model
// supports native tool-calling — replacing the hardcoded multimodality
// assumptions. mistral-large (text+image+file, no audio) and gemini-3.6-flash
// (full multimodal incl. audio) are the two real-world anchors.
func TestOpenRouterListModelsParsesCapabilities(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"data":[
				{"id":"mistralai/mistral-large-2512","name":"Mistral Large","context_length":262144,
				 "architecture":{"modality":"text+image+file->text","input_modalities":["text","image","file"]},
				 "supported_parameters":["tools","temperature"]},
				{"id":"google/gemini-3.6-flash","name":"Gemini","context_length":1000000,
				 "architecture":{"modality":"text+image+video+file+audio->text","input_modalities":["text","image","video","file","audio"]},
				 "supported_parameters":["temperature"]}
			]}`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK",
				Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		}),
	}, "sk-or-test")

	models, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels returned error: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("want 2 models, got %d", len(models))
	}
	// mistral-large: tools + image, but NOT audio/video.
	mistral := models[0]
	if !containsString(mistral.Capabilities, "tools") {
		t.Errorf("mistral capabilities = %v, want tools", mistral.Capabilities)
	}
	if !containsString(mistral.Capabilities, "image") {
		t.Errorf("mistral capabilities = %v, want image", mistral.Capabilities)
	}
	if containsString(mistral.Capabilities, "audio") {
		t.Errorf("mistral capabilities = %v, must not include audio", mistral.Capabilities)
	}
	// gemini: audio + video + image, but no tools.
	gemini := models[1]
	if !containsString(gemini.Capabilities, "audio") {
		t.Errorf("gemini capabilities = %v, want audio", gemini.Capabilities)
	}
	if !containsString(gemini.Capabilities, "video") {
		t.Errorf("gemini capabilities = %v, want video", gemini.Capabilities)
	}
	if containsString(gemini.Capabilities, "tools") {
		t.Errorf("gemini capabilities = %v, must not include tools", gemini.Capabilities)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestOpenRouterClientCompleteChat(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"model":"anthropic/claude-3.5-sonnet","choices":[{"message":{"content":"Hello"},"finish_reason":"stop"}],"usage":{"completion_tokens":4}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")

	result, err := client.CompleteChat(context.Background(), ChatRequest{Model: "anthropic/claude-3.5-sonnet"})
	if err != nil {
		t.Fatalf("CompleteChat returned error: %v", err)
	}
	if result.Content != "Hello" || result.Reason != "stop" || result.EvalTokens != 4 {
		t.Fatalf("result = %+v, want Content=Hello Reason=stop EvalTokens=4", result)
	}
}

func TestOpenRouterClientCompleteChatParsesCost(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"model":"anthropic/claude-3.5-sonnet","choices":[{"message":{"content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":25,"completion_tokens":4,"cost":0.0015}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")

	result, err := client.CompleteChat(context.Background(), ChatRequest{Model: "anthropic/claude-3.5-sonnet"})
	if err != nil {
		t.Fatalf("CompleteChat returned error: %v", err)
	}
	if result.PromptTokens != 25 || result.EvalTokens != 4 {
		t.Fatalf("tokens = %d prompt / %d completion, want 25 / 4", result.PromptTokens, result.EvalTokens)
	}
	if result.CostMicros != 1500 {
		t.Fatalf("cost = %d micros, want 1500 (usage.cost 0.0015 USD)", result.CostMicros)
	}
}

func TestOpenRouterClientMissingAPIKey(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			t.Fatal("request should not be sent without an API key")
			return nil, nil
		}),
	}, "")

	if _, err := client.CompleteChat(context.Background(), ChatRequest{Model: "anthropic/claude-3.5-sonnet"}); err == nil {
		t.Fatal("expected an error when the API key is empty")
	}
}

func TestOpenRouterClientMapsUnauthorized(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"invalid key"}}`)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-bad")

	_, err := client.CompleteChat(context.Background(), ChatRequest{Model: "anthropic/claude-3.5-sonnet"})
	if err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("err = %v, want an authentication-failed error", err)
	}
}

// TestOpenRouterClientUpstreamFinishReasonError reproduces a recorded failure:
// OpenRouter returns HTTP 200 with choices[0].finish_reason:"error" when the
// upstream provider rejected the request after it was accepted (e.g. a model
// that doesn't honor a strict json_schema). The provider's explanation rides in
// the choice content. The adapter must surface this as a Go error carrying that
// detail — not a successful-looking completion with Reason:"error" that the
// harness would treat as an empty plan and silently move past.
func TestOpenRouterClientUpstreamFinishReasonError(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"model":"google/gemini-3.5-flash","choices":[{"message":{"content":"upstream rejected strict json_schema"},"finish_reason":"error"}],"usage":{"completion_tokens":0}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")

	_, err := client.CompleteChat(context.Background(), ChatRequest{Model: "google/gemini-3.5-flash"})
	if err == nil {
		t.Fatal("expected an error for finish_reason:error, got nil — the harness would treat this as a completed-but-empty plan")
	}
	if !strings.Contains(err.Error(), "upstream rejected strict json_schema") {
		t.Fatalf("err = %q, want the upstream message from the choice content surfaced", err.Error())
	}
}

// TestOpenRouterClientUpstreamFinishReasonErrorWithoutDetail covers the
// fail-safe message when the provider returned finish_reason:"error" but no
// explanatory content: the adapter must still return a non-empty Go error so
// the harness step is marked failed rather than dropped.
func TestOpenRouterClientUpstreamFinishReasonErrorWithoutDetail(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"model":"google/gemini-3.5-flash","choices":[{"message":{"content":""},"finish_reason":"error"}],"usage":{"completion_tokens":0}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")

	_, err := client.CompleteChat(context.Background(), ChatRequest{Model: "google/gemini-3.5-flash"})
	if err == nil || err.Error() == "" {
		t.Fatalf("err = %v, want a non-empty error for a detail-less finish_reason:error", err)
	}
}

func TestOpenRouterClientMapsRateLimit(t *testing.T) {
	client := newOpenRouterClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Status:     "429 Too Many Requests",
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit exceeded"}}`)),
				Header:     http.Header{},
			}, nil
		}),
	}, "sk-or-test")

	_, err := client.CompleteChat(context.Background(), ChatRequest{Model: "anthropic/claude-3.5-sonnet"})
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("err = %v, want a rate-limited error", err)
	}
}

func TestStrictJSONSchemaStripsUnsupportedKeywords(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"toolCalls"},
		"properties": map[string]any{
			"toolCalls": map[string]any{
				"type":     "array",
				"maxItems": 3,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"name"},
					"properties": map[string]any{
						"name":      map[string]any{"type": "string", "enum": []string{"read_file"}},
						"timeoutMs": map[string]any{"type": "integer", "minimum": 1},
					},
				},
			},
		},
	}

	got, ok := strictJSONSchema(schema).(map[string]any)
	if !ok {
		t.Fatalf("strictJSONSchema returned %T, want map[string]any", strictJSONSchema(schema))
	}

	toolCalls := got["properties"].(map[string]any)["toolCalls"].(map[string]any)
	if _, present := toolCalls["maxItems"]; present {
		t.Errorf("maxItems survived the strip pass: %+v", toolCalls)
	}
	items := toolCalls["items"].(map[string]any)
	timeout := items["properties"].(map[string]any)["timeoutMs"].(map[string]any)
	if _, present := timeout["minimum"]; present {
		t.Errorf("minimum survived the strip pass in a nested item: %+v", timeout)
	}
}

func TestStrictJSONSchemaPromotesAndWidensOptionalProperties(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"name"},
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "enum": []string{"read_file", "write_file"}},
			"path": map[string]any{"type": "string"},
		},
	}

	got := strictJSONSchema(schema).(map[string]any)

	required, _ := got["required"].([]string)
	if len(required) != 2 {
		t.Fatalf("required = %v, want both name and path promoted", required)
	}

	// name was already required: it must NOT be widened to nullable, and its
	// enum must survive untouched.
	name := got["properties"].(map[string]any)["name"].(map[string]any)
	if name["type"] != "string" {
		t.Errorf("required property widened to %v, want plain string", name["type"])
	}
	if enum, ok := name["enum"].([]string); !ok || len(enum) != 2 {
		t.Errorf("enum mangled: %+v", name["enum"])
	}

	// path was optional: it must become nullable so strict mode can require it.
	path := got["properties"].(map[string]any)["path"].(map[string]any)
	union, ok := path["type"].([]string)
	if !ok || len(union) != 2 || union[0] != "string" || union[1] != "null" {
		t.Errorf("optional property type = %v, want [string null]", path["type"])
	}
}

func TestStrictJSONSchemaLeavesAlreadyStrictSchemaIntact(t *testing.T) {
	// triageResponseSchema is already strict-compatible; it must round-trip
	// with no nullable widening, since every property is already required.
	got := strictJSONSchema(triageResponseSchema()).(map[string]any)

	for name, raw := range got["properties"].(map[string]any) {
		prop := raw.(map[string]any)
		if _, widened := prop["type"].([]string); widened {
			t.Errorf("property %q widened to a nullable union, want plain type", name)
		}
	}
	if len(got["required"].([]string)) != 6 {
		t.Errorf("required = %v, want the original six (incl. mediaEdit and imageEdit)", got["required"])
	}
}

func TestOpenRouterChatBodyEmitsStrictResponseFormat(t *testing.T) {
	body := openRouterChatBody(ChatRequest{
		Model:  "anthropic/claude-3.5-sonnet",
		Format: triageResponseSchema(),
	}, false)

	format, ok := body["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("response_format = %+v, want a map", body["response_format"])
	}
	if format["type"] != "json_schema" {
		t.Errorf("response_format.type = %v, want json_schema", format["type"])
	}
	schema, ok := format["json_schema"].(map[string]any)
	if !ok {
		t.Fatalf("json_schema = %+v, want a map", format["json_schema"])
	}
	if schema["strict"] != true {
		t.Errorf("strict = %v, want true", schema["strict"])
	}
	if name, _ := schema["name"].(string); name == "" {
		t.Error("json_schema.name is empty; OpenRouter requires a name")
	}
	if _, ok := schema["schema"].(map[string]any); !ok {
		t.Errorf("json_schema.schema = %+v, want the derived schema", schema["schema"])
	}
}

func TestOpenRouterChatBodyDerivesStrictVariantOfPlanSchema(t *testing.T) {
	// The planner schema carries maxItems and partial required, both of which
	// strict mode rejects. The body must send the derived variant, not the raw
	// schema the harness authored for Ollama.
	raw := harnessToolPlanSchema(defaultHarnessToolRegistry(context.Background(), defaultAppConfig(), nil))
	body := openRouterChatBody(ChatRequest{Model: "m", Format: raw}, false)

	sent := body["response_format"].(map[string]any)["json_schema"].(map[string]any)["schema"].(map[string]any)
	toolCalls := sent["properties"].(map[string]any)["toolCalls"].(map[string]any)
	if _, present := toolCalls["maxItems"]; present {
		t.Errorf("maxItems reached OpenRouter: %+v", toolCalls)
	}

	// The harness's own schema must be untouched — Ollama still needs maxItems.
	if _, present := raw["properties"].(map[string]any)["toolCalls"].(map[string]any)["maxItems"]; !present {
		t.Error("strictJSONSchema mutated the caller's schema; Ollama's path must stay byte-identical")
	}
}

func TestOpenRouterChatBodyOmitsResponseFormatWithoutSchema(t *testing.T) {
	body := openRouterChatBody(ChatRequest{Model: "m"}, false)
	if _, present := body["response_format"]; present {
		t.Errorf("response_format sent for a schema-less request: %+v", body)
	}
}

// TestOpenRouterChatBodyOptsIntoStreamUsage pins the stream_options.include_usage
// opt-in: spec-strict OpenAI-compatible servers omit usage from every chunk
// without it, leaving token telemetry empty for streamed answers.
func TestOpenRouterChatBodyOptsIntoStreamUsage(t *testing.T) {
	streamed := openRouterChatBody(ChatRequest{Model: "m"}, true)
	options, ok := streamed["stream_options"].(map[string]any)
	if !ok || options["include_usage"] != true {
		t.Fatalf("stream_options = %+v, want include_usage:true on a streaming call", streamed["stream_options"])
	}

	nonStreamed := openRouterChatBody(ChatRequest{Model: "m"}, false)
	if _, present := nonStreamed["stream_options"]; present {
		t.Errorf("stream_options sent on a non-streaming call: %+v", nonStreamed["stream_options"])
	}
}

func TestOpenRouterChatBodyMapsPortableSamplingOptions(t *testing.T) {
	body := openRouterChatBody(ChatRequest{
		Model: "m",
		Options: map[string]any{
			"temperature": 0,
			"num_predict": 4096,
			"num_ctx":     8192,
		},
	}, false)

	if body["temperature"] != 0 {
		t.Errorf("temperature = %v, want 0 — the harness relies on deterministic JSON", body["temperature"])
	}
	if body["max_tokens"] != 4096 {
		t.Errorf("max_tokens = %v, want num_predict mapped to 4096", body["max_tokens"])
	}
	if _, present := body["num_ctx"]; present {
		t.Errorf("num_ctx leaked to OpenRouter: %+v", body)
	}
	if _, present := body["num_predict"]; present {
		t.Errorf("num_predict leaked to OpenRouter unmapped: %+v", body)
	}
}

// TestOpenRouterChatBodyRewritesPlannerToolEvidence reproduces the 400 seen on
// the first OpenRouter planner turn that needed tools:
//
//	tool message has no preceding assistant tool_calls
//
// The format-schema planner emits an assistant message with no tool_calls
// followed by role:"tool" observations. Ollama accepts that; the OpenAI wire
// format does not.
func TestOpenRouterChatBodyRewritesPlannerToolEvidence(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig())
	results := []HarnessToolResult{
		{Name: "list_files", Status: "completed", Result: map[string]any{"files": []string{"a.go"}}},
	}

	// Exactly what prepareChatTurnLoop appends on the format-schema path.
	messages := []ChatMessage{{Role: "user", Content: "List all files in my workspace."}}
	messages = append(messages, engine.plannerAssistantMessage(false, ChatCompletionResult{Content: `{"brief":"list the files"}`}))
	messages = append(messages, toolResultMessages(results)...)

	body := openRouterChatBody(ChatRequest{Model: "anthropic/claude-3.5-sonnet", Messages: messages}, false)

	sent := body["messages"].([]map[string]any)
	for i, msg := range sent {
		if msg["role"] == "tool" {
			t.Fatalf("message %d kept role %q with no preceding assistant tool_calls — OpenRouter rejects this with 400", i, msg["role"])
		}
	}
	// The observation itself must survive the rewrite, or the planner re-plans blind.
	last := sent[len(sent)-1]
	if last["role"] != "user" {
		t.Fatalf("last message role = %v, want user", last["role"])
	}
	if content, _ := last["content"].(string); !strings.Contains(content, "list_files") {
		t.Fatalf("tool observation lost in rewrite: %+v", last)
	}
}

func TestOpenRouterChatBodyKeepsToolMessagesBackedByToolCalls(t *testing.T) {
	// When the assistant genuinely made native tool calls, role:"tool" is the
	// correct shape and must survive untouched.
	body := openRouterChatBody(ChatRequest{
		Model: "m",
		Messages: []ChatMessage{
			{Role: "assistant", ToolCalls: []ToolCall{{Type: "function", Function: ToolFunction{Name: "list_files"}}}},
			{Role: "tool", Content: `{"name":"list_files","status":"completed"}`},
		},
	}, false)

	sent := body["messages"].([]map[string]any)
	if sent[1]["role"] != "tool" {
		t.Fatalf("tool message backed by tool_calls was rewritten to %v; native tool-calling would break", sent[1]["role"])
	}
}

func TestOpenRouterChatBodyMergesConsecutiveToolObservations(t *testing.T) {
	// Converting each observation to its own user message would emit
	// consecutive user roles, which some providers also reject.
	body := openRouterChatBody(ChatRequest{
		Model: "m",
		Messages: []ChatMessage{
			{Role: "assistant", Content: "{}"},
			{Role: "tool", Content: `{"name":"list_files"}`},
			{Role: "tool", Content: `{"name":"read_file"}`},
		},
	}, false)

	sent := body["messages"].([]map[string]any)
	if len(sent) != 2 {
		t.Fatalf("got %d messages, want the two observations merged into one user message: %+v", len(sent), sent)
	}
	merged, _ := sent[1]["content"].(string)
	if !strings.Contains(merged, "list_files") || !strings.Contains(merged, "read_file") {
		t.Fatalf("merged message dropped an observation: %q", merged)
	}
}

// A 1x1 PNG: the smallest valid image payload the frontend could attach,
// used to exercise the image_url content-part path without depending on a
// fixture file.
const onePNGPixelBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

// TestOpenRouterChatBodyEmitsImageURLContentParts covers the central fix: an
// attached image must reach OpenRouter as an OpenAI image_url content part,
// not the Ollama-shaped top-level "images" key OpenRouter silently ignores.
func TestOpenRouterChatBodyEmitsImageURLContentParts(t *testing.T) {
	dataURL := "data:image/png;base64," + onePNGPixelBase64
	body := openRouterChatBody(ChatRequest{
		Model: "openai/gpt-4o",
		Messages: []ChatMessage{
			{Role: "user", Content: "describe this", Images: []string{dataURL}},
		},
	}, false)

	sent := body["messages"].([]map[string]any)
	if len(sent) != 1 {
		t.Fatalf("got %d messages, want 1: %+v", len(sent), sent)
	}
	msg := sent[0]
	if msg["role"] != "user" {
		t.Fatalf("role = %v, want user", msg["role"])
	}
	if _, hasImagesKey := msg["images"]; hasImagesKey {
		t.Errorf("Ollama-shaped top-level images key leaked to OpenRouter: %+v", msg)
	}
	parts, ok := msg["content"].([]map[string]any)
	if !ok {
		t.Fatalf("content = %T, want a content-parts array — the image must ride a content part", msg["content"])
	}
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want [text, image_url]: %+v", len(parts), parts)
	}
	if parts[0]["type"] != "text" || parts[0]["text"] != "describe this" {
		t.Errorf("text part = %+v, want {type:text text:\"describe this\"}", parts[0])
	}
	if parts[1]["type"] != "image_url" {
		t.Fatalf("image part type = %v, want image_url", parts[1]["type"])
	}
	imageURL, ok := parts[1]["image_url"].(map[string]any)
	if !ok {
		t.Fatalf("image_url = %T, want a map", parts[1]["image_url"])
	}
	if url, _ := imageURL["url"].(string); url != dataURL {
		t.Errorf("image_url.url = %q, want the data URL passed through", url)
	}
}

// TestOpenRouterChatBodyWrapsBareBase64AsDataURL covers what the frontend
// actually sends: a bare base64 string (no data: prefix). OpenRouter needs a
// fully-formed data URL inside image_url, so the renderer must wrap and sniff.
func TestOpenRouterChatBodyWrapsBareBase64AsDataURL(t *testing.T) {
	body := openRouterChatBody(ChatRequest{
		Model: "openai/gpt-4o",
		Messages: []ChatMessage{
			{Role: "user", Images: []string{onePNGPixelBase64}},
		},
	}, false)

	msg := body["messages"].([]map[string]any)[0]
	parts, ok := msg["content"].([]map[string]any)
	if !ok {
		t.Fatalf("content = %T, want a content-parts array", msg["content"])
	}
	if len(parts) != 1 || parts[0]["type"] != "image_url" {
		t.Fatalf("parts = %+v, want a single image_url part", parts)
	}
	url, _ := parts[0]["image_url"].(map[string]any)["url"].(string)
	// No text content was provided, so only the image part should appear, and the
	// bare base64 must be wrapped with a sniffed image/png MIME type.
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Errorf("url = %q, want a data:image/png;base64,... URL", url)
	}
	if !strings.HasSuffix(url, onePNGPixelBase64) {
		t.Errorf("url = %q, want the original base64 payload preserved", url)
	}
}

// TestOpenRouterChatBodyDropsMalformedImages covers the fail-closed posture: a
// malformed image entry (here, a hydrated /atelier-artifact/ history URL) is
// dropped rather than poisoning the request, and a message whose images all
// drop reverts to plain string content so we never emit an empty content array.
func TestOpenRouterChatBodyDropsMalformedImages(t *testing.T) {
	body := openRouterChatBody(ChatRequest{
		Model: "openai/gpt-4o",
		Messages: []ChatMessage{
			{Role: "user", Content: "hi", Images: []string{"/atelier-artifact/does/not/exist.png"}},
		},
	}, false)

	msg := body["messages"].([]map[string]any)[0]
	if parts, ok := msg["content"].([]map[string]any); ok {
		t.Fatalf("malformed-only image list produced a content-parts array %+v; want plain string content", parts)
	}
	if content, _ := msg["content"].(string); content != "hi" {
		t.Errorf("content = %q, want \"hi\" reverted to plain string content", content)
	}
	if _, hasImagesKey := msg["images"]; hasImagesKey {
		t.Errorf("images key leaked: %+v", msg)
	}
}

// TestOpenRouterWireMessagesPreservesToolCallsOnAssistant guards the native
// tool-calling history path: an assistant message carrying tool_calls must
// still serialize them through the new content-parts renderer.
func TestOpenRouterWireMessagesPreservesToolCallsOnAssistant(t *testing.T) {
	rendered := openRouterWireMessages([]ChatMessage{
		{
			Role:      "assistant",
			Content:   "",
			ToolCalls: []ToolCall{{Type: "function", Function: ToolFunction{Name: "list_files"}}},
		},
	})
	if len(rendered) != 1 {
		t.Fatalf("got %d messages, want 1: %+v", len(rendered), rendered)
	}
	msg := rendered[0]
	if msg["role"] != "assistant" {
		t.Fatalf("role = %v, want assistant", msg["role"])
	}
	calls, ok := msg["tool_calls"].([]ToolCall)
	if !ok {
		t.Fatalf("tool_calls = %T, want []ToolCall preserved through the renderer", msg["tool_calls"])
	}
	if len(calls) != 1 || calls[0].Function.Name != "list_files" {
		t.Fatalf("tool_calls = %+v, want one list_files call", calls)
	}
}

// A minimal valid WAV (RIFF/WAVE, mono 8kHz, zero-length data) whose bytes pass
// isAudioBytes; small enough to inline as a base64 literal.
const oneWAVBase64 = "UklGRiQAAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YQAAAAA="

// TestOpenRouterChatBodyEmitsInputAudioContentParts covers audio input: an
// attached audio (data:audio/wav;base64,...) must render as an OpenAI
// input_audio content part with the format split off from the data URL.
func TestOpenRouterChatBodyEmitsInputAudioContentParts(t *testing.T) {
	dataURL := "data:audio/wav;base64," + oneWAVBase64
	body := openRouterChatBody(ChatRequest{
		Model: "openai/gpt-4o",
		Messages: []ChatMessage{
			{Role: "user", Content: "transcribe this", Audios: []string{dataURL}},
		},
	}, false)

	msg := body["messages"].([]map[string]any)[0]
	if _, hasAudiosKey := msg["audios"]; hasAudiosKey {
		t.Errorf("top-level audios key leaked to OpenRouter: %+v", msg)
	}
	parts, ok := msg["content"].([]map[string]any)
	if !ok {
		t.Fatalf("content = %T, want a content-parts array — audio must ride a content part", msg["content"])
	}
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want [text, input_audio]: %+v", len(parts), parts)
	}
	if parts[0]["type"] != "text" || parts[0]["text"] != "transcribe this" {
		t.Errorf("text part = %+v, want {type:text text:\"transcribe this\"}", parts[0])
	}
	if parts[1]["type"] != "input_audio" {
		t.Fatalf("audio part type = %v, want input_audio", parts[1]["type"])
	}
	inputAudio, ok := parts[1]["input_audio"].(map[string]any)
	if !ok {
		t.Fatalf("input_audio = %T, want a map", parts[1]["input_audio"])
	}
	if data, _ := inputAudio["data"].(string); data != oneWAVBase64 {
		t.Errorf("input_audio.data = %q, want the bare base64 payload", data)
	}
	if format, _ := inputAudio["format"].(string); format != "wav" {
		t.Errorf("input_audio.format = %q, want wav (derived from audio/wav)", format)
	}
}

// TestOpenRouterInputAudioMapsMpegToMp3 covers the OpenAI format-name quirk:
// MIME audio/mpeg must become format "mp3", not "mpeg".
func TestOpenRouterInputAudioMapsMpegToMp3(t *testing.T) {
	dataURL := "data:audio/mpeg;base64," + oneWAVBase64
	body := openRouterChatBody(ChatRequest{
		Model:    "openai/gpt-4o",
		Messages: []ChatMessage{{Role: "user", Audios: []string{dataURL}}},
	}, false)

	parts := body["messages"].([]map[string]any)[0]["content"].([]map[string]any)
	inputAudio := parts[0]["input_audio"].(map[string]any)
	if format, _ := inputAudio["format"].(string); format != "mp3" {
		t.Errorf("format = %q, want mp3 for audio/mpeg", format)
	}
}

// TestOpenRouterChatBodyDropsMalformedAudios covers fail-closed for audio: a
// non-data-URL, non-base64 entry is dropped, and a message whose audios all
// drop reverts to plain string content.
func TestOpenRouterChatBodyDropsMalformedAudios(t *testing.T) {
	body := openRouterChatBody(ChatRequest{
		Model: "openai/gpt-4o",
		Messages: []ChatMessage{
			{Role: "user", Content: "hi", Audios: []string{"/atelier-artifact/clip.wav", "not-base64!!!"}},
		},
	}, false)

	msg := body["messages"].([]map[string]any)[0]
	if parts, ok := msg["content"].([]map[string]any); ok {
		t.Fatalf("malformed-only audios produced a content-parts array %+v; want plain string content", parts)
	}
	if content, _ := msg["content"].(string); content != "hi" {
		t.Errorf("content = %q, want \"hi\" reverted to plain string content", content)
	}
}

// TestOpenRouterChatBodyEmitsImagesAndAudiosTogether covers a mixed-attachment
// message: text, then image_url parts, then input_audio parts, in that order.
func TestOpenRouterChatBodyEmitsImagesAndAudiosTogether(t *testing.T) {
	imageURL := "data:image/png;base64," + onePNGPixelBase64
	audioURL := "data:audio/wav;base64," + oneWAVBase64
	body := openRouterChatBody(ChatRequest{
		Model: "openai/gpt-4o",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "look and listen",
			Images:  []string{imageURL},
			Audios:  []string{audioURL},
		}},
	}, false)

	parts := body["messages"].([]map[string]any)[0]["content"].([]map[string]any)
	if len(parts) != 3 {
		t.Fatalf("got %d parts, want [text, image_url, input_audio]: %+v", len(parts), parts)
	}
	if parts[0]["type"] != "text" {
		t.Errorf("part 0 = %v, want text", parts[0]["type"])
	}
	if parts[1]["type"] != "image_url" {
		t.Errorf("part 1 = %v, want image_url", parts[1]["type"])
	}
	if parts[2]["type"] != "input_audio" {
		t.Errorf("part 2 = %v, want input_audio", parts[2]["type"])
	}
}
