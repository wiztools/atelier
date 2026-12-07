package main

// composition_reference.go — the video composition's half of an @-mentioned
// saved revision: how a composition document is read into the outline the
// models see, and what the notes say a composition is. The plumbing both
// revision kinds share — resolution, the token lookup, the budgets, the two
// notes — lives in editor_reference.go; the comic's half is
// comic_reference.go.

import (
	"fmt"
	"strings"
)

// newCompositionRevision reads a mentioned composition document for the
// models.
func newCompositionRevision(content HistoryContent, data []byte) editorRevision {
	doc, err := parseCompositionDoc(data)
	return editorRevision{
		content:       content,
		kind:          "composition",
		noun:          "video composition",
		editor:        "the video composer",
		notMedia:      "not a video",
		name:          compositionName(doc),
		describe:      "It describes the EDIT — the clips in timeline order, which source each one uses and which part of it, the transition between neighbours, and every audio lane's segments with their gains, fades, and ducks. It does not play anything: you know what each source is (its id, length, and size) and where it sits on the timeline, not what it shows or sounds like.",
		unreadable:    "you cannot describe its timeline",
		unreadSummary: "its timeline cannot be summarized",
		limits:        compositionLimitsNote,
		outline:       func(compact bool, maxChars int) string { return compositionOutline(doc, compact, maxChars) },
		parseErr:      err,
	}
}

// compositionLimitsNote tells the primary model what a composition's outline
// lets it do — and that rendering and exporting are the composer's, since no
// tool renders a saved composition.
const compositionLimitsNote = "What this means for your reply. You CAN read, summarize, and critique this composition from the outline — its clip order and lengths, its pacing, its transitions, and its audio mix — and you CAN suggest edits to it (a trim, a different transition, a gain or a fade) or describe the sequence for the user to apply in the composer. You CANNOT change the composition: no tool trims, rearranges, transitions, mixes, renders, or exports it — that is the video composer's job (the composition card in the assets panel opens it). If the user asked for such a change, or for a render or an export, say plainly that it was not made and where it is done; never describe an edit, a render, or an export as if it happened. If the user asks what a clip shows or a recording sounds like, say that you have not seen or heard it — @-mentioning the source itself is how the tools reach it (screenshot_video for a frame, transcribe_audio for speech, and a vision-capable model for a still)."

// compositionOutlineLineMaxRunes caps one line of the compact outline.
const compositionOutlineLineMaxRunes = 360

// compositionOutline renders a document as text. compact keeps one line per
// clip (source, place on the timeline, the junction into the next) and one
// per audio lane; the full form details every clip — source range, timeline
// range, original-audio state, the junction on its own line — and every
// audio lane with each segment's range, gain, fades, and ducks. Clips and
// lanes are added whole until maxChars is spent (fitOutline) and the rest are
// counted in a closing line.
func compositionOutline(doc CompositionDoc, compact bool, maxChars int) string {
	return fitOutline(compositionOutlineFacts(doc), compositionOutlineGroups(doc, compact), "", maxChars, func(omitted int) string {
		return fmt.Sprintf("[… %d more item(s) not detailed — the outline was cut to fit; narrow the ask to a clip or a lane.]", omitted)
	})
}

// compositionName is a document's title, defaulting an unnamed one the way
// the validator does on save.
func compositionName(doc CompositionDoc) string {
	if name := strings.TrimSpace(doc.Name); name != "" {
		return name
	}
	return compositionDefaultName
}

// compositionSeconds words a length or a position with its unit in the join
// tools' shortest millisecond-precise form (10s, 0.5s, 19.54s).
func compositionSeconds(seconds float64) string {
	return formatJoinSeconds(seconds) + "s"
}

// compositionSpan words a source or timeline range ("0–10s").
func compositionSpan(from, to float64) string {
	return formatJoinSeconds(from) + "–" + formatJoinSeconds(to) + "s"
}

// compositionOutlineFacts is the outline's head: the title, the output frame,
// the sequence length, and the two section headings with their counts.
func compositionOutlineFacts(doc CompositionDoc) []string {
	stills := 0
	for _, clip := range doc.Video {
		if clip.Ref.Kind == "image" {
			stills++
		}
	}
	segments := 0
	for _, lane := range doc.AudioLanes {
		segments += len(lane.Segments)
	}
	video := "Video — no clips"
	if len(doc.Video) > 0 {
		video = "Video — " + pluralize(len(doc.Video), "clip")
		switch {
		case stills == 1:
			video += " (1 still)"
		case stills > 1:
			video += fmt.Sprintf(" (%d stills)", stills)
		}
		video += ":"
	}
	audio := "Audio — no lanes"
	if len(doc.AudioLanes) > 0 {
		audio = fmt.Sprintf("Audio — %s, %s:", pluralize(len(doc.AudioLanes), "lane"), pluralize(segments, "segment"))
	}
	return []string{
		fmt.Sprintf("Title: %q", compositionName(doc)),
		"Output: " + compositionOutlineOutput(doc),
		"Duration: " + compositionSeconds(compositionTimelineDuration(doc)) + " on the timeline",
		video,
		audio,
	}
}

// compositionOutlineOutput words the output frame: its size and frame rate,
// or the first clip's where the document inherits them, and how clips of
// another shape conform.
func compositionOutlineOutput(doc CompositionDoc) string {
	var b strings.Builder
	if doc.Output.Width > 0 && doc.Output.Height > 0 {
		fmt.Fprintf(&b, "%d×%d", doc.Output.Width, doc.Output.Height)
	} else {
		b.WriteString("the first clip's frame size")
	}
	if doc.Output.FPS > 0 {
		fmt.Fprintf(&b, " at %s fps", formatJoinSeconds(doc.Output.FPS))
	} else {
		b.WriteString(" at the first clip's frame rate (else 30)")
	}
	fit := strings.TrimSpace(doc.Output.Fit)
	switch fit {
	case compositionFitCrop:
		b.WriteString(" · clips of another shape are center-cropped")
	case compositionFitBlur:
		b.WriteString(" · clips of another shape are filled with a blurred copy")
	default:
		b.WriteString(" · clips of another shape are padded")
	}
	return b.String()
}

// compositionOutlineGroups renders one group per clip — its line, and in the
// full form the junction into its neighbour — then one per audio lane, in
// timeline order. start comes from compositionClipLayout, so a dissolve's
// overlap is already taken out of the ranges.
func compositionOutlineGroups(doc CompositionDoc, compact bool) [][]string {
	starts, _ := compositionClipLayout(doc)
	groups := make([][]string, 0, len(doc.Video)+len(doc.AudioLanes))
	for index, clip := range doc.Video {
		start := 0.0
		if index < len(starts) {
			start = starts[index]
		}
		if compact {
			line := fmt.Sprintf("clip %d: %s · %s on the timeline", index+1, compositionSource(clip.Ref, true, false), compositionSpan(start, start+clip.OutSeconds-clip.InSeconds))
			if index < len(doc.Video)-1 {
				line += " → " + compositionOutlineJunction(clip.Transition, index+2)
			}
			groups = append(groups, []string{"  " + compactString(line, compositionOutlineLineMaxRunes)})
			continue
		}
		lines := []string{"  " + compositionOutlineClip(index+1, clip, start)}
		if index < len(doc.Video)-1 {
			lines = append(lines, "    → "+compositionOutlineJunction(clip.Transition, index+2))
		}
		groups = append(groups, lines)
	}
	for index, lane := range doc.AudioLanes {
		groups = append(groups, compositionOutlineLane(index+1, lane, compact, doc))
	}
	return groups
}

// compositionOutlineClip describes one video-lane clip: its source with the
// facts the ref carries, the part of the source it uses (or how long a still
// holds), its place on the timeline, and its original-audio state.
func compositionOutlineClip(number int, clip CompositionClip, start float64) string {
	length := clip.OutSeconds - clip.InSeconds
	var b strings.Builder
	fmt.Fprintf(&b, "clip %d: %s", number, compositionSource(clip.Ref, false, false))
	if clip.Ref.Kind == "image" {
		fmt.Fprintf(&b, " · held %s", compositionSeconds(length))
	} else {
		fmt.Fprintf(&b, " · source %s", compositionSpan(clip.InSeconds, clip.OutSeconds))
	}
	fmt.Fprintf(&b, " · timeline %s", compositionSpan(start, start+length))
	switch {
	case clip.Audio.Detached:
		b.WriteString(" · original audio detached (it plays from an audio lane)")
	case clip.Audio.Muted:
		b.WriteString(" · original audio muted")
	case clip.Audio.GainDb != 0:
		fmt.Fprintf(&b, " · original audio at %s dB", formatJoinSeconds(clip.Audio.GainDb))
	}
	return b.String()
}

// compositionOutlineJunction words what follows a clip at its end: a hard
// cut, or the transition's kind and length and how the original audio
// crosses it. next is the 1-based index of the clip that follows.
func compositionOutlineJunction(transition *CompositionTransition, next int) string {
	if transition == nil {
		return fmt.Sprintf("hard cut into clip %d", next)
	}
	line := fmt.Sprintf("%s %s into clip %d", transition.Kind, compositionSeconds(transition.Seconds), next)
	if transition.AudioCrossfade {
		return line + " (the original audio crossfades)"
	}
	return line + " (the original audio cuts hard)"
}

// compositionOutlineLane describes one audio lane: its header with the lane's
// own gain or mute, then (full form) each segment on its own line with its
// range, its place on the timeline, and its mix controls.
func compositionOutlineLane(number int, lane CompositionLane, compact bool, doc CompositionDoc) []string {
	header := fmt.Sprintf("lane %d %q", number, strings.TrimSpace(lane.Name))
	switch {
	case lane.Muted:
		header += " (muted)"
	case lane.GainDb != 0:
		header += fmt.Sprintf(" (gain %s dB)", formatJoinSeconds(lane.GainDb))
	}
	if compact {
		segments := make([]string, 0, len(lane.Segments))
		for _, segment := range lane.Segments {
			segments = append(segments, fmt.Sprintf("%s · %s on the timeline", compositionSource(segment.Ref, true, true), compositionSpan(segment.StartSeconds, segment.StartSeconds+segment.OutSeconds-segment.InSeconds)))
		}
		return []string{header + ": " + compactString(strings.Join(segments, " / "), compositionOutlineLineMaxRunes)}
	}
	lines := []string{header + ":"}
	for _, segment := range lane.Segments {
		lines = append(lines, "  "+compositionOutlineSegment(segment, doc))
	}
	return lines
}

// compositionOutlineSegment describes one audio-lane segment: its source,
// the part of it the segment uses, its place on the timeline, and its mix
// controls — gain, edge fades, duck ranges (relative to the segment's own
// start, as the document stores them), and the clip a detached segment
// came from.
func compositionOutlineSegment(segment CompositionSegment, doc CompositionDoc) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s · source %s · timeline %s", compositionSource(segment.Ref, false, true), compositionSpan(segment.InSeconds, segment.OutSeconds), compositionSpan(segment.StartSeconds, segment.StartSeconds+segment.OutSeconds-segment.InSeconds))
	if segment.GainDb != 0 {
		fmt.Fprintf(&b, " · gain %s dB", formatJoinSeconds(segment.GainDb))
	}
	if segment.FadeInSeconds > 0 {
		fmt.Fprintf(&b, " · fade in %s", compositionSeconds(segment.FadeInSeconds))
	}
	if segment.FadeOutSeconds > 0 {
		fmt.Fprintf(&b, " · fade out %s", compositionSeconds(segment.FadeOutSeconds))
	}
	for _, duck := range segment.Ducks {
		fmt.Fprintf(&b, " · ducked %s dB over %s of the segment", formatJoinSeconds(duck.GainDb), compositionSpan(duck.StartSeconds, duck.EndSeconds))
	}
	if segment.DetachedFromClipID != "" {
		fmt.Fprintf(&b, " · detached from clip %s", compositionClipNumber(doc, segment.DetachedFromClipID))
	}
	return b.String()
}

// compositionClipNumber words the 1-based position of the clip an id names —
// "?" when the document holds no such clip.
func compositionClipNumber(doc CompositionDoc, clipID string) string {
	for index, clip := range doc.Video {
		if clip.ID == clipID {
			return fmt.Sprint(index + 1)
		}
	}
	return "?"
}

// compositionSource describes a media ref: its @-token — the form the user
// can mention the source by — and the facts the ref carries. compact keeps
// only the kind and a source's length; the full form adds a video's frame
// size, frame rate, and audio, and a still's pixel size. audioLane says the
// ref sits on an audio lane, where a video's sound is detached audio: it is
// described as that rather than as footage.
func compositionSource(ref CompositionMediaRef, compact, audioLane bool) string {
	id := strings.TrimSpace(ref.ArtifactID)
	token := "(no source)"
	if id != "" {
		token = "@" + assetMentionLabel(id)
	}
	length := ""
	if ref.DurationSeconds > 0 {
		length = ", " + compositionSeconds(ref.DurationSeconds) + " long"
	}
	switch ref.Kind {
	case "image":
		if compact || ref.Width <= 0 || ref.Height <= 0 {
			return token + " (still)"
		}
		return fmt.Sprintf("%s (still, %d×%d)", token, ref.Width, ref.Height)
	case "video":
		if audioLane {
			if compact || ref.DurationSeconds <= 0 {
				return token + " (its audio)"
			}
			return token + " (video" + length + " — its audio)"
		}
		if compact {
			return token + " (video" + strings.TrimSuffix(length, " long") + ")"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s (video%s", token, length)
		if ref.Width > 0 && ref.Height > 0 {
			fmt.Fprintf(&b, ", %d×%d", ref.Width, ref.Height)
		}
		if ref.FPS > 0 {
			fmt.Fprintf(&b, ", %s fps", formatJoinSeconds(ref.FPS))
		}
		if ref.HasAudio {
			b.WriteString(", with audio")
		} else {
			b.WriteString(", silent")
		}
		b.WriteString(")")
		return b.String()
	case "audio":
		if compact {
			return token + " (audio" + strings.TrimSuffix(length, " long") + ")"
		}
		return token + " (audio" + length + ")"
	default:
		return token + " (" + compositionRefKindPhrase(ref.Kind) + ")"
	}
}
