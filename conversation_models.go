package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ConversationModelOverrides is the per-conversation model-selection override
// — the Settings → Models fields plus the primary chat model, scoped to one
// conversation. Every field is omitempty and empty means "inherit the live
// global Settings value" (differential semantics): only fields the user
// explicitly changed in this conversation are stored, so later global changes
// still reach the unset ones.
type ConversationModelOverrides struct {
	// PrimaryProvider/PrimaryModel override the primary chat role. The pair is
	// pinned together in the UI: touching either stores both.
	PrimaryProvider string `json:"primaryProvider,omitempty"`
	PrimaryModel    string `json:"primaryModel,omitempty"`
	// HarnessProvider/HarnessModel override the harness role (triage, skill
	// selection, planning).
	HarnessProvider string `json:"harnessProvider,omitempty"`
	HarnessModel    string `json:"harnessModel,omitempty"`
	// ImageProvider/ImageModel override generate_image's backend and model.
	// ImageModel lands on the slot the effective image provider reads
	// (fal Model / Replicate Model / OpenAICompatible Model / Ollama
	// Models.Image).
	ImageProvider string `json:"imageProvider,omitempty"`
	ImageModel    string `json:"imageModel,omitempty"`
	// VideoProvider overrides generate_video's backend ("fal" |
	// "replicate"); VideoModel/VideoImageModel land on the slots the
	// effective video provider reads, mirroring the ImageProvider/ImageModel
	// pair. VideoExtendModel and the transform slots (upscale, reframe,
	// restyle) follow the effective video provider the same way — their
	// resolvers route by it. The remaining fal endpoint fields still map 1:1
	// onto ConfigFal — their tools (keyframes, motion control, audio) are
	// fal-only with no provider dimension. Lipsync is the exception: it has
	// its own LipsyncProvider dimension below.
	VideoProvider   string `json:"videoProvider,omitempty"`
	VideoModel      string `json:"videoModel,omitempty"`
	VideoImageModel string `json:"videoImageModel,omitempty"`
	ImageEditModel  string `json:"imageEditModel,omitempty"`
	UpscaleModel    string `json:"upscaleModel,omitempty"`
	// InpaintProvider/InpaintModel override the image editor's mask-inpainting
	// backend and model, independent of the ordinary image pair the way
	// Models.InpaintProvider is independent of ImageProvider. The model lands
	// on the slot the effective inpaint provider reads (fal InpaintModel /
	// replicate InpaintModel).
	InpaintProvider    string `json:"inpaintProvider,omitempty"`
	InpaintModel       string `json:"inpaintModel,omitempty"`
	VideoExtendModel   string `json:"videoExtendModel,omitempty"`
	VideoMotionModel   string `json:"videoMotionModel,omitempty"`
	VideoKeyframeModel string `json:"videoKeyframeModel,omitempty"`
	VideoUpscaleModel  string `json:"videoUpscaleModel,omitempty"`
	VideoReframeModel  string `json:"videoReframeModel,omitempty"`
	VideoRestyleModel  string `json:"videoRestyleModel,omitempty"`
	// CharacterProvider overrides replace_character's backend ("fal" |
	// "runware") — its own dimension, the LipsyncProvider shape.
	// VideoCharacterModel overrides its model and lands on the slot the
	// effective character provider reads.
	CharacterProvider   string `json:"characterProvider,omitempty"`
	VideoCharacterModel string `json:"videoCharacterModel,omitempty"`
	// AudioModel overrides generate_speech's model. It lands on the slot the
	// effective speech provider reads (the ImageModel pair's contract):
	// SpeechProvider routes, so an ollama-pinned conversation stores the
	// model on the Ollama Speech slot, a replicate-pinned one on Replicate's
	// SpeechModel, everything else on fal's AudioModel — which is also where
	// records written before the provider dimension existed keep landing.
	// SoundEffectsModel/SoundEffectsVideoModel/AudioExtendModel follow
	// AudioProvider the same way (the TranscribeModel recipe); the rest of
	// the audio family (clone, design) stays fal-only 1:1 onto ConfigFal.
	SpeechProvider         string `json:"speechProvider,omitempty"`
	AudioModel             string `json:"audioModel,omitempty"`
	SoundEffectsModel      string `json:"soundEffectsModel,omitempty"`
	SoundEffectsVideoModel string `json:"soundEffectsVideoModel,omitempty"`
	AudioCloneModel        string `json:"audioCloneModel,omitempty"`
	AudioExtendModel       string `json:"audioExtendModel,omitempty"`
	VoiceDesignModel       string `json:"voiceDesignModel,omitempty"`
	// VoiceChangerModel overrides change_voice's model. fal-only like voice
	// design and cloning, so it lands 1:1 onto ConfigFal.VoiceChangerModel
	// whichever audio provider is pinned — an override on a non-fal
	// AudioProvider is dead config there until the provider is switched back.
	VoiceChangerModel string `json:"voiceChangerModel,omitempty"`
	// DialogueModel overrides generate_dialogue's model. It lands on the slot
	// the effective speech provider reads (the AudioModel contract directly
	// above): dialogue follows SpeechProvider, so the override routes with it.
	DialogueModel     string `json:"dialogueModel,omitempty"`
	TranscribeModel   string `json:"transcribeModel,omitempty"`
	LipsyncImageModel string `json:"lipsyncImageModel,omitempty"`
	LipsyncVideoModel string `json:"lipsyncVideoModel,omitempty"`
	// LipsyncProvider overrides lip_sync's backend ("fal" | "replicate") —
	// the InpaintProvider pattern one tool over: its own dimension, since
	// lipsync spans all three media kinds and follows neither the image nor
	// the video pair. The model slots above land on the ones the effective
	// provider reads.
	LipsyncProvider string `json:"lipsyncProvider,omitempty"`
	// AudioProvider overrides the NON-voice audio backend ("fal" |
	// "replicate") — generate_sound and add_sound_effects — the
	// LipsyncProvider shape one section over: its own dimension, since the
	// non-voice pair follows neither the speech nor the video backend, and
	// speech/extend/design/cloning route elsewhere regardless. The sound
	// slots above land on the ones the effective provider reads.
	AudioProvider string `json:"audioProvider,omitempty"`
	// TranscriptionProvider overrides transcribe_audio's backend — the Models
	// tab's Transcription & Subtitles section. WhisperModel/WhisperBinary/
	// WhisperVADModel are engine config the Settings → Local Tools tab edits
	// globally (ffmpeg's status); no UI pins them per conversation any more,
	// but records pinned before the move still overlay here, and the
	// frontend's next override save drops the stale pin rather than
	// re-emitting it.
	TranscriptionProvider string `json:"transcriptionProvider,omitempty"`
	WhisperModel          string `json:"whisperModel,omitempty"`
	WhisperBinary         string `json:"whisperBinary,omitempty"`
	WhisperVADModel       string `json:"whisperVADModel,omitempty"`
	// The generation defaults the Models tab edits. The planner can still vary
	// these per call — these are the per-conversation defaults the tools fall
	// back to. ImageSteps is the one int: 0 means inherit (normalize clamps
	// negatives away). VideoDuration is the one canonical duration the backend
	// reads for all three video paths; the Models tab's image-to-video and
	// extend duration pickers are frontend-only previews and ride no payload.
	// SoundDuration is generate_sound's default length ("auto" = the model
	// decides); AudioExtendDuration is extend_audio's default ADDED length
	// ("auto" = each extend model's own behavior).
	ImageAspectRatio    string `json:"imageAspectRatio,omitempty"`
	ImageSizePreset     string `json:"imageSizePreset,omitempty"`
	ImageSteps          int    `json:"imageSteps,omitempty"`
	VideoDuration       string `json:"videoDuration,omitempty"`
	VideoAspectRatio    string `json:"videoAspectRatio,omitempty"`
	VideoResolution     string `json:"videoResolution,omitempty"`
	SoundDuration       string `json:"soundDuration,omitempty"`
	AudioExtendDuration string `json:"audioExtendDuration,omitempty"`
}

// conversationModelOverridesActive reports whether any field is set — the
// record stores the struct nil unless it would change something.
func conversationModelOverridesActive(o ConversationModelOverrides) bool {
	return o != ConversationModelOverrides{}
}

// normalizeConversationModelOverrides trims every field and zeroes the ones
// that end up empty, so whitespace-only values inherit instead of overriding
// with a blank model.
func normalizeConversationModelOverrides(o ConversationModelOverrides) ConversationModelOverrides {
	fields := []*string{
		&o.PrimaryProvider, &o.PrimaryModel,
		&o.HarnessProvider, &o.HarnessModel,
		&o.ImageProvider, &o.ImageModel,
		&o.VideoProvider, &o.VideoModel, &o.VideoImageModel,
		&o.ImageEditModel, &o.UpscaleModel,
		&o.InpaintProvider, &o.InpaintModel,
		&o.VideoExtendModel, &o.VideoMotionModel, &o.VideoKeyframeModel, &o.VideoUpscaleModel, &o.VideoReframeModel, &o.VideoRestyleModel, &o.CharacterProvider, &o.VideoCharacterModel,
		&o.SpeechProvider, &o.AudioModel, &o.SoundEffectsModel, &o.SoundEffectsVideoModel, &o.AudioCloneModel, &o.AudioExtendModel, &o.VoiceDesignModel, &o.VoiceChangerModel, &o.DialogueModel, &o.TranscribeModel,
		&o.LipsyncImageModel, &o.LipsyncVideoModel, &o.LipsyncProvider, &o.AudioProvider,
		&o.TranscriptionProvider, &o.WhisperModel, &o.WhisperBinary, &o.WhisperVADModel,
		&o.ImageAspectRatio, &o.ImageSizePreset, &o.VideoDuration, &o.VideoAspectRatio, &o.VideoResolution, &o.SoundDuration, &o.AudioExtendDuration,
	}
	for _, field := range fields {
		*field = strings.TrimSpace(*field)
	}
	if o.ImageSteps < 0 {
		o.ImageSteps = 0
	}
	return o
}

// validateConversationModelOverrides checks the provider-name fields against
// the same whitelists mergeAppConfig enforces. Model ids are deliberately not
// validated — openai-compatible accepts arbitrary strings and there is no
// offline catalog to check against.
func validateConversationModelOverrides(o ConversationModelOverrides) error {
	for name, value := range map[string]string{
		"primaryProvider":       o.PrimaryProvider,
		"harnessProvider":       o.HarnessProvider,
		"imageProvider":         o.ImageProvider,
		"videoProvider":         o.VideoProvider,
		"inpaintProvider":       o.InpaintProvider,
		"lipsyncProvider":       o.LipsyncProvider,
		"characterProvider":     o.CharacterProvider,
		"audioProvider":         o.AudioProvider,
		"speechProvider":        o.SpeechProvider,
		"transcriptionProvider": o.TranscriptionProvider,
	} {
		switch name {
		case "imageProvider":
			if value != "" && value != "ollama" && value != "fal" && value != "replicate" && value != "runware" && value != "openai-compatible" {
				return fmt.Errorf("unknown image provider %q", value)
			}
		case "videoProvider":
			if value != "" && value != "fal" && value != "replicate" && value != "runware" {
				return fmt.Errorf("unknown video provider %q", value)
			}
		case "inpaintProvider":
			if value != "" && value != "fal" && value != "replicate" && value != "runware" {
				return fmt.Errorf("unknown inpaint provider %q", value)
			}
		case "lipsyncProvider":
			if value != "" && value != "fal" && value != "replicate" && value != "runware" {
				return fmt.Errorf("unknown lipsync provider %q", value)
			}
		case "characterProvider":
			if value != "" && value != "fal" && value != "runware" {
				return fmt.Errorf("unknown character provider %q", value)
			}
		case "audioProvider":
			if value != "" && value != "fal" && value != "replicate" && value != "runware" {
				return fmt.Errorf("unknown audio provider %q", value)
			}
		case "speechProvider":
			if value != "" && value != "fal" && value != "ollama" && value != "replicate" && value != "runware" {
				return fmt.Errorf("unknown speech provider %q", value)
			}
		case "transcriptionProvider":
			if value != "" && value != transcriptionProviderFal && value != transcriptionProviderLocalWhisper && value != transcriptionProviderReplicate && value != transcriptionProviderRunware {
				return fmt.Errorf("unknown transcription provider %q", value)
			}
		default:
			if value != "" && value != "ollama" && value != "openrouter" && value != "openai-compatible" {
				return fmt.Errorf("unknown %s %q", name, value)
			}
		}
	}
	return nil
}

// readConversationModelOverrides loads a conversation record solely to read
// its model overrides. Nil means no override (including legacy records
// written before the field existed). Like readConversationWorkspace this is a
// second small read of conversation.json at turn start, not per-round.
func readConversationModelOverrides(storage ConfigStorage, conversationID string) (*ConversationModelOverrides, error) {
	path, err := findConversationPath(storage, conversationID)
	if err != nil {
		return nil, err
	}
	var conversation HistoryConversation
	if err := readJSONFile(path, &conversation); err != nil {
		return nil, err
	}
	return conversation.ModelOverrides, nil
}

// requestModelOverrides returns the normalized turn-1 model override a
// ChatRequest carries for the conversation being created — nil when absent,
// all-empty, or whitespace-only. Both creation paths (writeChatConversation,
// writePendingChatConversation) pin it onto the new record; for existing
// conversations the field is ignored and the record wins.
func requestModelOverrides(req ChatRequest) *ConversationModelOverrides {
	if req.ModelOverrides == nil {
		return nil
	}
	normalized := normalizeConversationModelOverrides(*req.ModelOverrides)
	if !conversationModelOverridesActive(normalized) {
		return nil
	}
	return &normalized
}

// applyConversationModelOverrides overlays the conversation's model overrides
// onto the per-stream config copy before the HarnessEngine is built — the
// resolveTurnWorkspace pattern: one rewrite scopes harness routing
// (resolveHarnessTarget), tool-registry gating, every tool's default model
// (tools.Config), and gateway routing through h.config, with no per-callsite
// branching. The returned config is never persisted. Turn 2+ reads the
// override from the record. Turn 1 has no record yet, but the request may
// carry one for the conversation being created (ChatRequest.ModelOverrides,
// the workspace/project lifecycle): it is applied the same way so the first
// turn runs on it, and StartChatTurn persists it onto the new record
// (requestModelOverrides). A primary override also rewrites the request's
// model fields: the override wins over whatever the request carries.
func applyConversationModelOverrides(config AppConfig, req ChatRequest) (AppConfig, ChatRequest, error) {
	overrides := req.ModelOverrides
	if strings.TrimSpace(req.ConversationID) != "" {
		recordOverrides, err := readConversationModelOverrides(config.Storage, req.ConversationID)
		if err != nil {
			return config, req, err
		}
		// The record wins for an existing conversation — the request field is
		// turn-1-only and must never rewrite a live conversation's override.
		overrides = recordOverrides
	}
	if overrides == nil {
		return config, req, nil
	}
	// Normalize before overlay: a request-borne override hasn't been through
	// the mutator's trimming, and the first turn must run on exactly the
	// values the creation paths persist. Idempotent for record overrides,
	// which the mutator already normalized.
	normalized := normalizeConversationModelOverrides(*overrides)
	if !conversationModelOverridesActive(normalized) {
		return config, req, nil
	}
	return overlayModelOverrides(config, req, normalized)
}

// overlayModelOverrides is the pure applyConversationModelOverrides step: it
// never reads disk, so tests can drive it directly.
func overlayModelOverrides(config AppConfig, req ChatRequest, o ConversationModelOverrides) (AppConfig, ChatRequest, error) {
	// Primary pair. An unset field inherits from the global config — the
	// provider from Models.PrimaryProvider, the model from that provider's
	// global slot — and if that slot is empty too, the request's own model
	// (what the composer was showing) is the next best value rather than a
	// blank that would fail the turn.
	if o.PrimaryProvider != "" || o.PrimaryModel != "" {
		provider := chatProviderOrDefault(o.PrimaryProvider, config.Models.PrimaryProvider)
		model := o.PrimaryModel
		if model == "" {
			model = primaryModelSlot(config, provider)
		}
		if model == "" {
			model = strings.TrimSpace(req.Model)
		}
		if model == "" {
			model = strings.TrimSpace(req.SelectedModel)
		}
		if model != "" {
			config.Models.PrimaryProvider = provider
			setPrimaryModelSlot(&config, provider, model)
			req.Provider = provider
			req.Model = model
			req.SelectedModel = model
		}
	}
	// Harness pair, same inheritance rules. resolveHarnessTarget falls back
	// to the primary target when the provider's slot ends up empty, so an
	// inherited-empty model degrades gracefully instead of failing.
	if o.HarnessProvider != "" || o.HarnessModel != "" {
		provider := chatProviderOrDefault(o.HarnessProvider, config.Models.HarnessProvider)
		config.Models.HarnessProvider = provider
		if model := o.HarnessModel; model != "" {
			setHarnessModelSlot(&config, provider, model)
		}
	}
	if o.ImageProvider != "" {
		config.Models.ImageProvider = o.ImageProvider
	}
	if o.ImageModel != "" {
		// The image provider dimension includes "fal" and "replicate", which
		// the chat-provider normalizer must never see; validation at mutator
		// time keeps the values inside {ollama, fal, replicate,
		// openai-compatible, ""}.
		provider := o.ImageProvider
		if provider == "" {
			provider = config.Models.ImageProvider
		}
		switch provider {
		case "fal":
			config.Providers.Fal.Model = o.ImageModel
		case "replicate":
			config.Providers.Replicate.Model = o.ImageModel
		case "runware":
			config.Providers.Runware.Model = o.ImageModel
		case "openai-compatible":
			config.Providers.OpenAICompatible.Model = o.ImageModel
		default:
			config.Providers.Ollama.Models.Image = o.ImageModel
		}
	}
	if o.VideoProvider != "" {
		config.Models.VideoProvider = o.VideoProvider
	}
	if o.VideoModel != "" {
		// The video model override lands on the slot the effective video
		// provider reads — the ImageModel recipe.
		videoProvider := o.VideoProvider
		if videoProvider == "" {
			videoProvider = config.Models.VideoProvider
		}
		switch videoProvider {
		case "replicate":
			config.Providers.Replicate.VideoModel = o.VideoModel
		case "runware":
			config.Providers.Runware.VideoModel = o.VideoModel
		default:
			config.Providers.Fal.VideoModel = o.VideoModel
		}
	}
	if o.VideoImageModel != "" {
		videoProvider := o.VideoProvider
		if videoProvider == "" {
			videoProvider = config.Models.VideoProvider
		}
		switch videoProvider {
		case "replicate":
			config.Providers.Replicate.VideoImageModel = o.VideoImageModel
		case "runware":
			config.Providers.Runware.VideoImageModel = o.VideoImageModel
		default:
			config.Providers.Fal.VideoImageModel = o.VideoImageModel
		}
	}
	if o.ImageEditModel != "" {
		// The edit-model override follows the effective image provider too:
		// fal, Replicate, and Runware all expose a dedicated image-to-image
		// model, so a Replicate-pinned conversation edits with its Replicate
		// model and a runware-pinned one with its own editor.
		imageProvider := o.ImageProvider
		if imageProvider == "" {
			imageProvider = config.Models.ImageProvider
		}
		switch imageProvider {
		case "replicate":
			config.Providers.Replicate.ImageEditModel = o.ImageEditModel
		case "runware":
			config.Providers.Runware.ImageEditModel = o.ImageEditModel
		default:
			config.Providers.Fal.ImageEditModel = o.ImageEditModel
		}
	}
	if o.UpscaleModel != "" {
		// The upscale-model override follows the effective image provider —
		// upscale_image routes by it, so a Replicate-pinned conversation
		// upscales with its Replicate model.
		imageProvider := o.ImageProvider
		if imageProvider == "" {
			imageProvider = config.Models.ImageProvider
		}
		switch imageProvider {
		case "replicate":
			config.Providers.Replicate.UpscaleModel = o.UpscaleModel
		case "runware":
			config.Providers.Runware.UpscaleModel = o.UpscaleModel
		default:
			config.Providers.Fal.UpscaleModel = o.UpscaleModel
		}
	}
	if o.InpaintProvider != "" {
		// The inpaint provider overrides the editor's backend directly — it is
		// its own dimension (fal | replicate), validated at mutator time like
		// ImageProvider.
		config.Models.InpaintProvider = o.InpaintProvider
	}
	if o.InpaintModel != "" {
		// The inpaint-model override follows the effective inpaint provider —
		// the UpscaleModel recipe one dimension over: the editor routes by
		// InpaintProvider, so a Replicate-pinned conversation inpaints with
		// its Replicate model.
		inpaintProvider := o.InpaintProvider
		if inpaintProvider == "" {
			inpaintProvider = config.Models.InpaintProvider
		}
		switch inpaintProvider {
		case "replicate":
			config.Providers.Replicate.InpaintModel = o.InpaintModel
		case "runware":
			config.Providers.Runware.InpaintModel = o.InpaintModel
		default:
			config.Providers.Fal.InpaintModel = o.InpaintModel
		}
	}
	if o.VideoExtendModel != "" {
		// The extend override follows the effective video provider — extend
		// routes by it (resolveDefaultVideoExtendModel), the reframe rule.
		videoProvider := o.VideoProvider
		if videoProvider == "" {
			videoProvider = config.Models.VideoProvider
		}
		switch videoProvider {
		case "replicate":
			config.Providers.Replicate.VideoExtendModel = o.VideoExtendModel
		case "runware":
			config.Providers.Runware.VideoExtendModel = o.VideoExtendModel
		default:
			config.Providers.Fal.VideoExtendModel = o.VideoExtendModel
		}
	}
	if o.VideoMotionModel != "" {
		config.Providers.Fal.VideoMotionModel = o.VideoMotionModel
	}
	if o.VideoKeyframeModel != "" {
		config.Providers.Fal.VideoKeyframeModel = o.VideoKeyframeModel
	}
	if o.VideoUpscaleModel != "" {
		// The video-upscale override follows the effective video provider —
		// upscale_video routes by it, the image-upscale rule one dimension
		// over.
		videoProvider := o.VideoProvider
		if videoProvider == "" {
			videoProvider = config.Models.VideoProvider
		}
		switch videoProvider {
		case "replicate":
			config.Providers.Replicate.VideoUpscaleModel = o.VideoUpscaleModel
		case "runware":
			config.Providers.Runware.VideoUpscaleModel = o.VideoUpscaleModel
		default:
			config.Providers.Fal.VideoUpscaleModel = o.VideoUpscaleModel
		}
	}
	if o.VideoReframeModel != "" {
		// The reframe override follows the effective video provider, the
		// upscale rule.
		videoProvider := o.VideoProvider
		if videoProvider == "" {
			videoProvider = config.Models.VideoProvider
		}
		if videoProvider == "replicate" {
			config.Providers.Replicate.VideoReframeModel = o.VideoReframeModel
		} else {
			config.Providers.Fal.VideoReframeModel = o.VideoReframeModel
		}
	}
	if o.VideoRestyleModel != "" {
		// The restyle override follows the effective video provider, the
		// upscale rule.
		videoProvider := o.VideoProvider
		if videoProvider == "" {
			videoProvider = config.Models.VideoProvider
		}
		switch videoProvider {
		case "replicate":
			config.Providers.Replicate.VideoRestyleModel = o.VideoRestyleModel
		case "runware":
			config.Providers.Runware.VideoRestyleModel = o.VideoRestyleModel
		default:
			config.Providers.Fal.VideoRestyleModel = o.VideoRestyleModel
		}
	}
	if o.CharacterProvider != "" {
		// Applied BEFORE the model slot so its routing sees the overridden
		// provider (the LipsyncProvider order).
		config.Models.CharacterProvider = o.CharacterProvider
	}
	if o.VideoCharacterModel != "" {
		if resolveCharacterProvider(config) == "runware" {
			config.Providers.Runware.VideoCharacterModel = o.VideoCharacterModel
		} else {
			config.Providers.Fal.VideoCharacterModel = o.VideoCharacterModel
		}
	}
	if o.SpeechProvider != "" {
		// The speech provider overrides generate_speech's backend directly —
		// its own dimension (fal | ollama | replicate), validated at mutator
		// time like InpaintProvider. Applied BEFORE the AudioModel override
		// below so the model lands on the slot the overridden provider reads.
		config.Models.SpeechProvider = o.SpeechProvider
	}
	if o.AudioModel != "" {
		// The speech-model override follows the effective speech provider —
		// the TranscribeModel recipe one tool over. Speech was fal-only when
		// the field was named, so records written before the provider
		// dimension existed keep landing on fal's slot.
		switch resolveSpeechProvider(config) {
		case "ollama":
			config.Providers.Ollama.Models.Speech = o.AudioModel
		case "replicate":
			config.Providers.Replicate.SpeechModel = o.AudioModel
		case "runware":
			config.Providers.Runware.SpeechModel = o.AudioModel
		default:
			config.Providers.Fal.AudioModel = o.AudioModel
		}
	}
	if o.DialogueModel != "" {
		// The dialogue-model override follows the effective speech provider the
		// same way: generate_dialogue routes by Models.SpeechProvider, so the
		// override lands on that provider's dialogue slot. Applied after the
		// SpeechProvider overlay above for the same reason AudioModel is.
		switch resolveSpeechProvider(config) {
		case "replicate":
			config.Providers.Replicate.DialogueModel = o.DialogueModel
		case "runware":
			config.Providers.Runware.DialogueModel = o.DialogueModel
		case "ollama":
			// No dialogue slot exists on the local route; the override is dead
			// config until the provider is switched back, like a voice-changer
			// override under a non-fal audio provider.
		default:
			config.Providers.Fal.DialogueModel = o.DialogueModel
		}
	}
	if o.AudioProvider != "" {
		// The audio provider overrides the non-voice pair's backend directly
		// — its own dimension (fal | replicate), validated at mutator time
		// like InpaintProvider. Applied BEFORE the sound slots below so
		// their routing sees the overridden provider.
		config.Models.AudioProvider = o.AudioProvider
	}
	if o.SoundEffectsModel != "" || o.SoundEffectsVideoModel != "" || o.AudioExtendModel != "" {
		// The audio-slot overrides follow the effective audio provider —
		// the lipsync-slots recipe one section over: the executor and the
		// gateway route by Models.AudioProvider, so a Replicate-pinned
		// conversation generates sound and extends clips with its
		// Replicate models.
		provider := o.AudioProvider
		if provider == "" {
			provider = config.Models.AudioProvider
		}
		switch provider {
		case "replicate":
			if o.SoundEffectsModel != "" {
				config.Providers.Replicate.SoundEffectsModel = o.SoundEffectsModel
			}
			if o.SoundEffectsVideoModel != "" {
				config.Providers.Replicate.SoundEffectsVideoModel = o.SoundEffectsVideoModel
			}
			if o.AudioExtendModel != "" {
				config.Providers.Replicate.AudioExtendModel = o.AudioExtendModel
			}
		case "runware":
			// extend_audio has no runware backend (the gate closes), so the
			// extend override has nowhere to land here — the sound pair is
			// what the provider serves.
			if o.SoundEffectsModel != "" {
				config.Providers.Runware.SoundEffectsModel = o.SoundEffectsModel
			}
			if o.SoundEffectsVideoModel != "" {
				config.Providers.Runware.SoundEffectsVideoModel = o.SoundEffectsVideoModel
			}
		default:
			if o.SoundEffectsModel != "" {
				config.Providers.Fal.SoundEffectsModel = o.SoundEffectsModel
			}
			if o.SoundEffectsVideoModel != "" {
				config.Providers.Fal.SoundEffectsVideoModel = o.SoundEffectsVideoModel
			}
			if o.AudioExtendModel != "" {
				config.Providers.Fal.AudioExtendModel = o.AudioExtendModel
			}
		}
	}
	if o.AudioCloneModel != "" {
		config.Providers.Fal.AudioCloneModel = o.AudioCloneModel
	}
	if o.VoiceDesignModel != "" {
		config.Providers.Fal.VoiceDesignModel = o.VoiceDesignModel
	}
	if o.VoiceChangerModel != "" {
		config.Providers.Fal.VoiceChangerModel = o.VoiceChangerModel
	}
	if o.TranscribeModel != "" {
		// The override lands on the slot the effective transcription
		// provider reads (the ImageModel pair's contract): a replicate-pinned
		// conversation (explicitly, or via the global default) stores the
		// model on the Replicate slot, everything else on fal's.
		provider := o.TranscriptionProvider
		if provider == "" {
			provider = config.Models.TranscriptionProvider
		}
		switch provider {
		case transcriptionProviderReplicate:
			config.Providers.Replicate.TranscribeModel = o.TranscribeModel
		case transcriptionProviderRunware:
			config.Providers.Runware.TranscribeModel = o.TranscribeModel
		default:
			config.Providers.Fal.TranscribeModel = o.TranscribeModel
		}
	}
	if o.LipsyncProvider != "" {
		// The lipsync provider overrides lip_sync's backend directly — its
		// own dimension (fal | replicate), validated at mutator time like
		// InpaintProvider. Applied BEFORE the model slots below so their
		// routing sees the overridden provider.
		config.Models.LipsyncProvider = o.LipsyncProvider
	}
	if o.LipsyncImageModel != "" || o.LipsyncVideoModel != "" {
		// The lipsync-slot overrides follow the effective lipsync provider —
		// the TranscribeModel recipe one tool over: the executor routes by
		// Models.LipsyncProvider, so a Replicate-pinned conversation lip
		// syncs with its Replicate models.
		provider := o.LipsyncProvider
		if provider == "" {
			provider = config.Models.LipsyncProvider
		}
		switch provider {
		case "replicate":
			if o.LipsyncImageModel != "" {
				config.Providers.Replicate.LipsyncImageModel = o.LipsyncImageModel
			}
			if o.LipsyncVideoModel != "" {
				config.Providers.Replicate.LipsyncVideoModel = o.LipsyncVideoModel
			}
		case "runware":
			if o.LipsyncImageModel != "" {
				config.Providers.Runware.LipsyncImageModel = o.LipsyncImageModel
			}
			if o.LipsyncVideoModel != "" {
				config.Providers.Runware.LipsyncVideoModel = o.LipsyncVideoModel
			}
		default:
			if o.LipsyncImageModel != "" {
				config.Providers.Fal.LipsyncImageModel = o.LipsyncImageModel
			}
			if o.LipsyncVideoModel != "" {
				config.Providers.Fal.LipsyncVideoModel = o.LipsyncVideoModel
			}
		}
	}
	if o.TranscriptionProvider != "" {
		config.Models.TranscriptionProvider = o.TranscriptionProvider
	}
	if o.WhisperModel != "" {
		config.Providers.Local.Whisper.Model = o.WhisperModel
	}
	if o.WhisperBinary != "" {
		config.Providers.Local.Whisper.Binary = o.WhisperBinary
	}
	if o.WhisperVADModel != "" {
		config.Providers.Local.Whisper.VADModel = o.WhisperVADModel
	}
	if o.ImageAspectRatio != "" {
		config.Generation.Image.AspectRatio = o.ImageAspectRatio
	}
	if o.ImageSizePreset != "" {
		config.Generation.Image.SizePreset = o.ImageSizePreset
	}
	if o.ImageSteps > 0 {
		config.Generation.Image.Steps = o.ImageSteps
	}
	if o.VideoDuration != "" {
		config.Generation.Video.Duration = o.VideoDuration
	}
	if o.VideoAspectRatio != "" {
		config.Generation.Video.AspectRatio = o.VideoAspectRatio
	}
	if o.VideoResolution != "" {
		config.Generation.Video.Resolution = o.VideoResolution
	}
	if o.SoundDuration != "" {
		config.Generation.Audio.Duration = o.SoundDuration
	}
	if o.AudioExtendDuration != "" {
		config.Generation.Audio.ExtendDuration = o.AudioExtendDuration
	}
	return config, req, nil
}

// chatProviderOrDefault normalizes a chat provider id the way
// resolvedPrimaryModelAndProvider does: unknown or empty falls back to the
// given default ("ollama" behavior for anything unrecognized).
func chatProviderOrDefault(provider, fallback string) string {
	switch strings.TrimSpace(provider) {
	case "openrouter", "openai-compatible", "ollama":
		return strings.TrimSpace(provider)
	}
	if fallback == "openrouter" || fallback == "openai-compatible" {
		return fallback
	}
	return "ollama"
}

func primaryModelSlot(config AppConfig, provider string) string {
	switch provider {
	case "openrouter":
		return strings.TrimSpace(config.Providers.OpenRouter.Primary)
	case "openai-compatible":
		return strings.TrimSpace(config.Providers.OpenAICompatible.Primary)
	}
	return strings.TrimSpace(config.Providers.Ollama.Models.Primary)
}

func setPrimaryModelSlot(config *AppConfig, provider, model string) {
	switch provider {
	case "openrouter":
		config.Providers.OpenRouter.Primary = model
	case "openai-compatible":
		config.Providers.OpenAICompatible.Primary = model
	default:
		config.Providers.Ollama.Models.Primary = model
	}
}

func setHarnessModelSlot(config *AppConfig, provider, model string) {
	switch provider {
	case "openrouter":
		config.Providers.OpenRouter.Harness = model
	case "openai-compatible":
		config.Providers.OpenAICompatible.Harness = model
	default:
		config.Providers.Ollama.Models.Harness = model
	}
}

// SetConversationModelOverrides replaces (or clears, when every field is
// empty) the per-conversation model-selection override. Refused while the
// conversation is streaming — the append path rewrites conversation.json from
// its own load, and a concurrent override would clobber one of the two
// writes. This is the one sanctioned mutation of ModelOverrides after
// creation, like MoveConversationToProject for ProjectID.
func (a *App) SetConversationModelOverrides(conversationID string, overrides ConversationModelOverrides) (ConversationSummary, error) {
	a.editSubmitMu.Lock()
	defer a.editSubmitMu.Unlock()
	config, err := loadReadyConfig()
	if err != nil {
		return ConversationSummary{}, err
	}
	if a.conversationStreaming(conversationID) || a.editOpRunning(conversationID) {
		return ConversationSummary{}, errors.New("this conversation is still running; wait for it to finish before changing its model overrides")
	}
	normalized := normalizeConversationModelOverrides(overrides)
	if err := validateConversationModelOverrides(normalized); err != nil {
		return ConversationSummary{}, err
	}
	return setConversationModelOverrides(config.Storage, conversationID, normalized)
}

// setConversationModelOverrides is the package-level record rewrite behind
// the bound mutator: read, reject deleted, swap the field (nil when nothing
// is active), bump UpdatedAt, rewrite conversation.json only — artifacts and
// turns never move.
func setConversationModelOverrides(storage ConfigStorage, conversationID string, overrides ConversationModelOverrides) (ConversationSummary, error) {
	conversationPath, err := findConversationPath(storage, conversationID)
	if err != nil {
		return ConversationSummary{}, err
	}
	var conversation HistoryConversation
	if err := readJSONFile(conversationPath, &conversation); err != nil {
		return ConversationSummary{}, err
	}
	if conversation.DeletedAt != "" {
		return ConversationSummary{}, fmt.Errorf("conversation %s is deleted", conversationID)
	}
	if conversationModelOverridesActive(overrides) {
		conversation.ModelOverrides = &overrides
	} else {
		conversation.ModelOverrides = nil
	}
	conversation.UpdatedAt = time.Now().Format(time.RFC3339)
	if err := writeJSONFile(conversationPath, conversation); err != nil {
		return ConversationSummary{}, err
	}
	return conversationSummaryFrom(conversation), nil
}
