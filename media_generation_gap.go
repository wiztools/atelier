package main

import "strings"

// Media-generation capability gap (first-run UX, mirroring local_ffmpeg.go and
// local_images.go). When triage routes a turn to a generation mode
// (video/audio) but no matching generate_* tool is configured, the harness has
// no way to produce the media. Left unguided, a small final model fills the
// vacuum with a fabricated "queued / rendering shortly" confirmation for a clip
// that never existed. These helpers carry the same code-authored note +
// deterministic fallback pattern the local-edit gaps use, so the user always
// learns the capability is absent and how to enable it.

// generationForceToolTask is the toolTask the harness hands the planner when it
// force-tools a generation mode triage left un-tooled even though the registry
// carries the matching generate_* tool: it names the deliverable so the plan
// emits the call. The video case names extension explicitly because weak triage
// models keep looking for a dedicated extend tool that does not exist —
// generate_video IS the extension path.
func generationForceToolTask(mode string) string {
	switch mode {
	case "video":
		return "Generate the requested video using the generate_video tool; extending or continuing an attached or recent clip is also a generate_video call."
	case "audio":
		return "Generate the requested audio using the generate_speech, generate_dialogue, generate_sound, generate_voice, extend_audio, or add_sound_effects tool (generate_dialogue for a conversation between several speakers; add_sound_effects when the sound is requested against a video)."
	default:
		return "Generate the requested media using the matching generate_* tool."
	}
}

// generationToolNamesByMode maps a triage generation responseMode to the
// generate_* tool names that could satisfy it. A mode is available when the
// registry carries at least one of them. Image is included for completeness;
// in practice image mode is force-routed to the planner before this check (see
// RunChatStream), so only video and audio reach the capability-gap guard.
func generationToolNamesByMode(mode string) []string {
	switch mode {
	case "image":
		return []string{"generate_image"}
	case "video":
		return []string{"generate_video"}
	case "audio":
		return []string{"generate_speech", "generate_dialogue", "generate_sound", "generate_voice", "extend_audio", "add_sound_effects"}
	default:
		return nil
	}
}

// generationToolAvailable reports whether the registry can satisfy a generation
// responseMode. It is the capability half of the gap check: triage decides the
// user wants generated media, this decides whether Atelier actually has a tool
// for it. Cross-checking the registry (rather than trusting triage's needsTools
// alone) keeps a triage mistake from injecting a false "not configured" note
// when the tool is in fact present.
func generationToolAvailable(registry HarnessToolRegistry, mode string) bool {
	for _, name := range generationToolNamesByMode(mode) {
		if _, ok := registry.Get(name); ok {
			return true
		}
	}
	return false
}

// generationMediaKindPhrase renders the media noun used in the user- and
// model-facing gap notices. Distinct from generationMediaType ("audio clip"):
// the notices read better with the plain kind ("audio", "video", "images").
func generationMediaKindPhrase(mode string) string {
	switch mode {
	case "video":
		return "video"
	case "audio":
		return "audio"
	case "image":
		return "images"
	default:
		return ""
	}
}

// mediaGenUnavailableNote is the code-authored note delivered to the final
// model — as its own trailing user message, never in the system prompt — when
// triage routed the turn to a generation mode but no matching generate_* tool
// is configured. It states the capability is absent (not broken) and the exact
// remedy to relay, so the model cannot pass off a from-knowledge answer as a
// queued render. Empty for non-generation modes. The airplane variant names
// airplane mode as the cause — "add a fal.ai key" would be false advice while
// the mode blocks every cloud provider. speechProvider (the effective
// generate_speech backend, regardless of the mode) shapes the audio case: the
// Ollama route appends the local text-to-speech remedy — the gap firing there
// means the slot is empty, and choosing one needs no key and survives
// airplane mode; the Replicate and Runware routes append their key remedies
// for speech when the sound tools still name fal's key — a fal key would
// light up nothing for speech there. audioProvider names the AudioProvider
// selection: the audio gap's key remedy follows it (the generate_sound gate
// checks the routed provider's key), so a replicate- or runware-pinned setup
// must be told about that provider's key, not a fal key that would light up
// nothing.
func mediaGenUnavailableNote(mode string, airplane bool, speechProvider string, audioProvider string) string {
	kind := generationMediaKindPhrase(mode)
	if kind == "" {
		return ""
	}
	localSpeech := ""
	if mode == "audio" && speechProvider == "ollama" {
		localSpeech = " Speech generation can also run locally: choosing an Ollama speech model (e.g. phonon) in Settings → Models, under Speech Provider, enables it with no API key — airplane mode included."
	}
	if airplane {
		return "Atelier note: the user's latest request asks Atelier to generate or extend " + kind +
			", but airplane mode is on, so Atelier will not contact a cloud provider and has no local tool that can do it. " +
			"Do not claim the " + kind + " was created, queued, or is rendering, and do not attempt it through other tools. " +
			"Tell the user plainly that " + kind + " generation needs a cloud provider, which airplane mode blocks: turning it off in Settings → Providers re-enables it." +
			localSpeech
	}
	if mode == "audio" && audioProvider == "runware" {
		return "Atelier note: the user's latest request asks Atelier to generate or extend " + kind +
			", but no " + kind + " generation model is configured on this machine, so Atelier has no tool that can do it. " +
			"Do not claim the " + kind + " was created, queued, or is rendering, and do not attempt it through other tools. " +
			"Tell the user plainly that " + kind + " generation needs a one-time setup: add a Runware API key and choose a " + kind +
			" model in Settings → Providers (the Audio Provider there is set to Runware), and Atelier enables it automatically on the next message." +
			localSpeech
	}
	if mode == "audio" && audioProvider == "replicate" {
		return "Atelier note: the user's latest request asks Atelier to generate or extend " + kind +
			", but no " + kind + " generation model is configured on this machine, so Atelier has no tool that can do it. " +
			"Do not claim the " + kind + " was created, queued, or is rendering, and do not attempt it through other tools. " +
			"Tell the user plainly that " + kind + " generation needs a one-time setup: add a Replicate API token and choose a " + kind +
			" model in Settings → Providers (the Audio Provider there is set to Replicate), and Atelier enables it automatically on the next message." +
			localSpeech
	}
	otherSpeech := ""
	switch {
	case mode == "audio" && speechProvider == "replicate":
		otherSpeech = " Speech generation is set to run on Replicate (Settings → Models, Speech Provider): that half needs a Replicate API token and a speech model there, not the fal.ai key."
	case mode == "audio" && speechProvider == "runware":
		otherSpeech = " Speech generation is set to run on Runware (Settings → Models, Speech Provider): that half needs a Runware API key and a speech model there, not the fal.ai key."
	}
	return "Atelier note: the user's latest request asks Atelier to generate or extend " + kind +
		", but no " + kind + " generation model is configured on this machine, so Atelier has no tool that can do it. " +
		"Do not claim the " + kind + " was created, queued, or is rendering, and do not attempt it through other tools. " +
		"Tell the user plainly that " + kind + " generation needs a one-time setup: add a fal.ai API key and choose a " + kind +
		" model in Settings → Providers, and Atelier enables it automatically on the next message." +
		localSpeech + otherSpeech
}

// mediaGenFallbackNotice returns the deterministic one-line blockquote for the
// chat reply when a generation capability is missing and the final model's
// answer did not already name the remedy — mirroring mediaEditFallbackNotice.
// Empty when the capability is available, the mode is not a generation mode, or
// the answer already covered the remedy (fal.ai, the Replicate token on a
// replicate audio or speech route, the Runware key on a runware route, or
// Ollama on the local speech route).
func mediaGenFallbackNotice(unavailable bool, mode string, assistantContent string, airplane bool, speechProvider string, audioProvider string) string {
	if !unavailable {
		return ""
	}
	kind := generationMediaKindPhrase(mode)
	if kind == "" {
		return ""
	}
	lower := strings.ToLower(assistantContent)
	localSpeech := mode == "audio" && speechProvider == "ollama"
	replicateSpeech := mode == "audio" && speechProvider == "replicate"
	runwareSpeech := mode == "audio" && speechProvider == "runware"
	runwareAudio := mode == "audio" && audioProvider == "runware"
	replicateAudio := mode == "audio" && audioProvider == "replicate"
	if airplane {
		if strings.Contains(lower, "airplane mode") {
			return ""
		}
		if localSpeech && strings.Contains(lower, "ollama") {
			return ""
		}
		notice := "> ⚠️ " + kind + " generation is unavailable while airplane mode is on — turn it off in Settings → Providers to use cloud " + kind + " models."
		if localSpeech {
			notice += " Speech can also run locally — pick an Ollama speech model in Settings."
		}
		return notice
	}
	if strings.Contains(lower, "fal.ai") || strings.Contains(lower, "settings → providers") {
		return ""
	}
	if mode == "audio" && (replicateAudio || replicateSpeech) && strings.Contains(lower, "replicate") {
		return ""
	}
	if mode == "audio" && (runwareAudio || runwareSpeech) && strings.Contains(lower, "runware") {
		return ""
	}
	if localSpeech && strings.Contains(lower, "ollama") {
		return ""
	}
	if runwareAudio {
		notice := "> ⚠️ " + kind + " generation isn't set up yet — add a Runware API key and choose a " + kind +
			" model in Settings → Providers, and Atelier picks it up automatically."
		if localSpeech {
			notice += " Or set Speech Provider to Ollama and pick a local speech model (e.g. phonon)."
		}
		return notice
	}
	if replicateAudio {
		notice := "> ⚠️ " + kind + " generation isn't set up yet — add a Replicate API token and choose a " + kind +
			" model in Settings → Providers, and Atelier picks it up automatically."
		if localSpeech {
			notice += " Or set Speech Provider to Ollama and pick a local speech model (e.g. phonon)."
		}
		return notice
	}
	notice := "> ⚠️ " + kind + " generation isn't set up yet — add a fal.ai API key and choose a " + kind +
		" model in Settings → Providers, and Atelier picks it up automatically."
	if localSpeech {
		notice += " Or set Speech Provider to Ollama and pick a local speech model (e.g. phonon)."
	}
	if replicateSpeech {
		notice += " Speech is set to Replicate — add a Replicate API token and pick a speech model under Speech Provider."
	}
	if runwareSpeech {
		notice += " Speech is set to Runware — add a Runware API key and pick a speech model under Speech Provider."
	}
	return notice
}

// voiceChangeUnavailableNote is the code-authored note delivered to the final
// model — as its own trailing user message, never in the system prompt — when
// triage routed the turn as a voice change but change_voice is not registered.
// Voice changing runs on fal.ai alone and follows the AudioProvider, so the
// note names every reason the tool can be absent in ONE remedy instead of
// making the model guess which applies: another audio provider, no fal.ai
// key, or an empty model slot. The airplane variant names airplane mode as the
// cause — "add a fal.ai key" would be false advice while the mode blocks
// every cloud provider. The note also draws the boundary against the tools
// the turn must NOT be answered with: a designed voice or generated speech is
// not a conversion of the user's clip.
func voiceChangeUnavailableNote(airplane bool) string {
	if airplane {
		return "Atelier note: the user's latest request asks Atelier to change the voice in an audio clip, " +
			"but airplane mode is on, so Atelier will not contact a cloud provider and has no local tool that can do it. " +
			"Do not claim the voice was changed, queued, or is processing, and do not attempt it through other tools. " +
			"Tell the user plainly that voice changing runs on fal.ai, which airplane mode blocks: turning it off in Settings → Providers re-enables it."
	}
	return "Atelier note: the user's latest request asks Atelier to change the voice in an audio clip, " +
		"but the voice changer is not enabled on this machine, so Atelier has no tool that can do it. " +
		"Do not claim the voice was changed, queued, or is processing, and do not attempt it through other tools — " +
		"designing a new voice or generating speech is not a conversion of the user's clip. " +
		"Tell the user plainly that voice changing runs on fal.ai and needs a one-time setup: " +
		"set Audio Provider to fal.ai and pick a Voice Changer model in Settings → Models, " +
		"and add a fal.ai API key in Settings → Providers if none is set — Atelier enables it automatically on the next message."
}

// voiceChangeFallbackNotice returns the deterministic one-line blockquote for
// the chat reply when the voice changer is absent and the final model's answer
// did not already name the remedy — mirroring mediaGenFallbackNotice. Empty
// when the tool was available, or the answer already pointed the user at
// fal.ai or the Models settings.
func voiceChangeFallbackNotice(unavailable bool, airplane bool, assistantContent string) string {
	if !unavailable {
		return ""
	}
	lower := strings.ToLower(assistantContent)
	if airplane {
		if strings.Contains(lower, "airplane mode") {
			return ""
		}
		return "> ⚠️ Voice changing is unavailable while airplane mode is on — turn it off in Settings → Providers to use fal.ai's voice changer."
	}
	if strings.Contains(lower, "fal.ai") || strings.Contains(lower, "settings → models") {
		return ""
	}
	return "> ⚠️ Voice changing isn't set up yet — it runs on fal.ai: set Audio Provider to fal.ai and pick a Voice Changer model in Settings → Models (with a fal.ai API key in Settings → Providers), and Atelier picks it up automatically."
}
