# Atelier

**Your desktop AI workshop — agentic chat and media generation, local or cloud.** Atelier wraps a model in a real agent loop — triage, planning, tool use, and per-action permission gates — so it can read files, run commands, and generate or transcribe media. Chat runs against local Ollama or cloud OpenRouter (with image and audio input attachments); images, video, audio, and transcription run locally (Ollama, images only) or via fal.ai. Cloud API keys are kept in the OS keychain; local-only stays fully offline.

It's a desktop app (Go + Wails + React), MIT licensed, and runs against your own Ollama endpoint or the cloud providers you configure.

> **What I believe:** humans will always have a creativity advantage over machines, and Atelier is a tool for leveraging it. The models draft; [the editors](#human-in-the-loop-editors) keep the final call in your hands.

<!-- TODO: add a hero screenshot showing a tool-use turn or the permission-approval dialog -->
<!-- ![Atelier](docs/screenshot.png) -->

> Status: early and macOS-first. Cross-platform builds (Windows/Linux) are supported by Wails and on the roadmap. Contributions welcome — see [Contributing](#contributing).

## How the harness works

Every turn runs through an agentic loop rather than a single model call:

- **Harness-model-first triage** — a configurable harness model first decides whether the turn even needs tools (`{needsTools, toolTask, reason}`). Knowledge questions are answered directly; only real work spins up the planner. This inverts the usual "always-tool-first" pattern and keeps simple turns fast. (The harness model defaults to the primary chat model and runs on either provider.)
- **Bounded planning loop** — when tools are needed, a separate tool model plans and executes actions for up to 3 rounds, within a 2-minute wall-clock budget and at most 3 tool calls per round. Tool results are fed back as `role:"tool"` messages so the planner re-plans on evidence instead of firing once and stopping.
- **Per-action permission gates** — write and exec actions require explicit approval in the UI. Read-only tools run without prompting.
- **Evidence-aware responses** — the final response model is told (in code, not by the planner) which tools actually ran and what failed, so it can't silently claim success that didn't happen.
- **Context management** — an explicit `num_ctx` (default 8192) is sent on every call, and the oldest history is trimmed to fit rather than letting Ollama truncate silently.

### Built-in tools

| Tool | Access | Notes |
| --- | --- | --- |
| `list_files` | read-only | Inspect files and directories within the workspace root. |
| `read_file` | read-only | Read text files, with a configurable size limit. |
| `write_file` | gated | Write or overwrite files within the workspace root; requires approval. |
| `run_command` | gated | Allowlisted commands (`cat`, `echo`, `find`, `grep`, `head`, `ls`, `pwd`, `rg`, `tail`, `wc`); unlisted or write/exec operations require permission. |
| `generate_image` | read-only | Invokes the configured image model (Ollama or fal.ai); registered only when an image model is set. |
| `generate_video` | read-only | fal.ai text-to-video or image-to-video (animates an attached image); registered only when a fal video model and key are configured. |
| `generate_speech` | read-only | fal.ai text-to-speech on the configured speech model (`audioModel`); registered only when a fal speech model and key are configured. |
| `generate_sound` | read-only | fal.ai music or sound-effect generation on the configured sound-effects model (`soundEffectsModel`); registered only when a fal sound model and key are configured. |
| `change_voice` | read-only | fal.ai voice changing (`fal-ai/elevenlabs/voice-changer`) on an attached or recent audio clip — the recording keeps its words and delivery and comes back in a named target voice; registered only while the audio provider is fal.ai and a fal key is configured. |
| `transcribe_audio` | read-only | fal.ai speech-to-text (fal-ai/wizper by default) on an attached audio clip; registered only when a fal key is configured. The transcript flows back as tool evidence. |
| `upscale_image` | read-only | fal.ai image upscaling on an attached image; registered only when a fal key is configured. |

All file and command operations are scoped to a configurable, per-conversation workspace root (default `~/Documents`), pinned when the conversation is created.

### Skills

Drop a `SKILL.md` file into `~/.agents/skills/<name>/` or `~/.atelier/skills/<name>/` and the harness can auto-select it and inject its instructions into the planner — domain-specific workflows without hardcoding them.

### Atelier tools

Chat can drive Atelier itself. Ask for a library with projects in it and the records land in the sidebar the moment the tool runs — there is nothing to click through:

| Tool | Access | Notes |
| --- | --- | --- |
| `list_libraries` | read-only | The libraries and the projects in each, with their ids and names. |
| `create_library` | gated | Creates a library, optionally with the named projects inside it — one call for the whole ask. |
| `create_project`, `rename_library`, `rename_project`, `set_project_notes` | gated | The rest of the tree. |
| `delete_library`, `delete_project` | gated | Hard deletes; the approval card shows what goes with them. |
| `save_skill`, `save_tool` | gated | Ask chat to write a skill or a tool for you (below). |

Libraries and projects are addressed by name or id. A name that matches nothing — or two things — comes back as an error listing the candidates, never a guess, and the reply says so.

### Tool packs

A tool pack is a JSON file that adds one command-backed tool to chat. Drop it into `~/.atelier/tools/` (every conversation) or `<workspace>/.atelier/tools/` (that workspace only) and it joins the next turn — no restart:

```json
{
  "name": "notify",
  "title": "Send a notification",
  "description": "Shows a notification with a title and a message. Use when the user asks to be notified or reminded about something.",
  "triage": "asking to send a notification or set a reminder",
  "params": [
    {"name": "title", "type": "string", "required": true, "description": "The headline.", "example": "Build finished"},
    {"name": "message", "type": "string", "description": "The body.", "example": "All tests passed."}
  ],
  "run": {"command": "./notify.sh", "args": ["-t", "{title}", "-m", "{message}"]}
}
```

- `name` is snake_case. `description` says when to call it; `triage` (optional) is one sentence telling the router which requests belong to it.
- `params` are flat: `string`, `integer`, `number`, `boolean`, or `stringList`. A required one carries an `example`.
- `run.command` is exec'd directly — no shell. A relative path resolves beside the pack file (ship the script with it); a bare name resolves on `PATH`. With `run.args`, each `{param}` receives that parameter's value; with none, the command reads every parameter as one JSON object on stdin. `run.cwd` (inside the workspace) and `run.timeoutMs` are optional.
- **Every call asks for approval**, with the exact command on the card. A pack can never replace a built-in tool, and a file that doesn't parse is skipped with its reason shown in Settings → Tools.
- To have chat write one, put the script in `.atelier/tools/` and ask: *"save this as a tool"* (`save_tool`). It is refused — with the reason — if it would not load.

Settings → Tools lists every pack from both folders. To switch any tool off by name, built-in or not, list it under `tools.disabledTools` in `config.json`:

```json
"tools": { "disabledTools": ["list_voices", "notify"] }
```

## Human-in-the-loop editors

Chat gets you a first draft; the editors are where you take over. Open any generated or attached asset in its editor from its chip in the chat or the assets panel, or just ask ("open this in the video editor"). No editor overwrites its source: each edit lands as a new result or revision you can compare, keep, or discard.

| Editor | What you do in it | Runs on |
| --- | --- | --- |
| **Image** | Crop to free or preset aspect ratios, or paint a selection and inpaint it with AI. | Crop is local; inpainting uses fal.ai or Replicate. |
| **Video** | **Trim & cut** by marking cuts on the timeline and removing ranges, with playback skipping the removed footage. **Reframe** to a new aspect ratio by placing crop markers over time, moving between them linearly or smoothly, or holding. | Local ffmpeg. |
| **Video composer** | Build a multi-clip sequence: arrange video clips and still images on a lane, drag to trim, add transitions, and mix audio lanes with gain, fades, and ducking. Render previews on demand or turn on auto-update, and export any saved revision. A project with no video becomes an audio mix. | Local ffmpeg. |
| **Comic** | Lay out a book page by page: freeform polygon or grid panels, art dragged in from a tray, and balloons, captions, and SFX lettering. Export the book to PDF, or a page to PNG. | Fully local. |
| **Audio** | Trim and cut recordings against a waveform. | Local ffmpeg. |
| **Subtitle** | Review SRT/VTT cues against linked playback, with a checklist for overlaps and reading speed. | Fully local. |
| **Markdown & screenplay** | Edit documents in a split source and live preview. Fountain screenplays get scene outlines and export to PDF or Final Draft (`.fdx`). | Fully local. |
| **Document compare** | Read a side-by-side or unified diff of two documents, stepping through changes by section. Read-only. | Fully local. |

The local editors need no API key and keep working in airplane mode. The ffmpeg-based ones need `ffmpeg` installed (`brew install ffmpeg`).

**Inpainting in the image editor**
- Painting a selection marks the pixels an AI model may change. Brush and Subtract (Option-drag) with undo/redo, zoom/pan, and a before/after compare.
- Each edit session is a child conversation of the original chat, keeping the full operation chain (prompt, selection, provider/model, cost) and the source image untouched. A chosen result can be copied back into the original conversation with **Add to original chat**.
- Runs on a verified mask-capable model for the configured **Inpaint Provider** (fal.ai by default, Replicate supported) — pick the model in Settings → Models → Inpainting. The selection guides the model; its full output is kept, including changes outside the selection. A notice reports detected outside-selection changes and output-size differences; the result retains the model’s original pixels and dimensions. Editing costs whatever the provider bills and is shown on each iteration.

## Capabilities

**Chat providers**
- **Ollama** (local) — configurable endpoint, defaulting to `http://localhost:11434`. Reads models from `/api/tags`, detects vision and image-generation capability via `/api/show`, and streams chat from `/api/chat` into the UI through Wails runtime events.
- **OpenRouter** (cloud) — any OpenAI-compatible chat model. Send vision and audio input as OpenAI content parts (`image_url`, `input_audio`); the OpenRouter adapter translates the harness's canonical message shape into the wire format both providers accept.

**Multimodal input**
- Attach **images** (file picker, paste, or drag-and-drop) — sent as `image_url` parts on OpenRouter and base64 `images` arrays on Ollama. Vision-capable models receive them directly.
- Attach **audio** — sent as `input_audio` parts on OpenRouter, or transcribed via the `transcribe_audio` tool on any provider. The same attach button handles both kinds.

**Media generation (via fal.ai or Ollama)**
- **Images** — locally via Ollama (`/api/generate`) or via fal.ai, with configurable width, height, and steps.
- **Video** — fal.ai text-to-video and image-to-video (animates an attached image).
- **Audio** — fal.ai text-to-speech, music, and sound effects.
- **Transcription** — fal.ai speech-to-text (`fal-ai/wizper`) on attached audio.
- **Upscaling** — fal.ai image upscaling on attached images.

**Agent loop & tooling**
- Skills — see [Skills](#skills) below.
- Per-conversation workspace root, pinned at creation and immutable thereafter.

**Persistence**
- Conversations and generated artifacts under `~/.atelier/history`, with full per-turn telemetry (triage decision, plans, tool calls, results, and tool notices).
- Cloud API keys (OpenRouter, fal.ai) stored in the OS keychain — never written to config.json.

## Prerequisites

- [Ollama](https://ollama.com) running locally with at least one chat model pulled.
- [Go 1.27+](https://go.dev/dl/)
- [Node.js](https://nodejs.org) (for the Vite frontend)
- [Wails CLI v2](https://wails.io/docs/gettingstarted/installation): `go install github.com/wailsapp/wails/v2/cmd/wails@latest`

## Development

```sh
wails dev
```

Wails runs the Vite frontend and the Go desktop backend together. In browser development mode, Wails exposes a dev server at `http://localhost:34115`.

## Build

```sh
go test ./...
npm run build --prefix frontend
wails build
```

The packaged macOS app is produced at:

```sh
build/bin/Atelier.app
```

## Ollama models

Recommended local starting points:

- Chat: `gpt-oss:20b`, `mistral-small3.1:latest`, or another general model.
- Vision input: `llava:7b` or another multimodal model.
- Image generation: `x/z-image-turbo:latest` or `x/flux2-klein:4b`.

Video generation, audio generation, transcription, and image upscaling run via fal.ai (there are no local Ollama endpoints for these) — configure a fal API key in Settings to enable them.

## Configuration

Atelier stores local preferences in:

```sh
~/.atelier/config.json
```

The file is versioned and hierarchical so more providers, model profiles, generation defaults, and UI preferences can be added without flattening the schema. The `models` block selects which provider runs the primary chat model, the harness model (triage, skill selection, planning), and image generation; the per-provider `models` blocks name the concrete model IDs. Cloud API keys live in the OS keychain, not here.

```json
{
  "version": 1,
  "storage": {
    "root": "~/.atelier",
    "history": "~/.atelier/history",
    "artifacts": "~/.atelier/history"
  },
  "models": {
    "primaryProvider": "ollama",
    "harnessProvider": "ollama",
    "imageProvider": "ollama"
  },
  "providers": {
    "ollama": {
      "baseURL": "http://localhost:11434",
      "models": {
        "primary": "mistral-small3.1:latest",
        "harness": "mistral-small3.1:latest",
        "image": "x/z-image-turbo:latest"
      },
      "numCtx": 8192
    },
    "openrouter": {},
    "fal": {
      "videoModel": "fal-ai/kling-video/v2/master/text-to-video",
      "audioModel": "fal-ai/elevenlabs/tts/multilingual-v2",
      "soundEffectsModel": "fal-ai/elevenlabs/sound-effects/v2",
      "transcribeModel": "fal-ai/wizper",
      "upscaleModel": "fal-ai/esrgan"
    }
  },
  "prompts": {
    "system": "You are Atelier, a precise local AI collaborator."
  },
  "generation": {
    "image": {
      "width": 768,
      "height": 768,
      "steps": 24
    },
    "video": {
      "duration": "5",
      "aspectRatio": "16:9"
    }
  },
  "ui": {
    "mode": "chat"
  }
}
```

On startup, Atelier creates the storage root and history scaffold:

```text
~/.atelier/
  config.json
  history/
    conversations/
    indexes/
```

Generated media (images, video, audio) and attached inputs (audio attachments) are stored as conversation folders with `conversation.json`, turn JSON files, and artifact files under `artifacts/`.

## Contributing

Atelier is early and single-author — contributions and feedback are welcome. Good areas to jump in:

- Windows/Linux builds and testing (the Wails stack already supports them).
- New harness tools and `SKILL.md` workflows.
- Frontend polish and UX.

Open an issue to discuss a change before a large PR, and run `go test ./...` before submitting.

## License

[MIT](LICENSE) © 2026 WizTools.org
