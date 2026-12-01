package main

// The markdown editor's Go surface — the subtitle editor's document sibling:
// resolve a md_ artifact into the editor's text, and commit an edited doc
// back into its conversation as a NEW artifact (the source is never
// overwritten, mirroring every other editor). Deliberately session-free and
// renderer-free: the source IS the artifact, so nothing is parsed or
// validated beyond "is text" — the review checklist (outline, warnings,
// stats) lives in the frontend's markdownModel.ts against the same bytes.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"atelier/internal/document"
)

// markdownArtifactExtension reports ".md" or ".fountain" when a history
// content entry is a markdown artifact — the two dialects of the document
// editor, one HistoryContent type. The path extension is the direct identity
// (writeMarkdownAttachment lands one of the two); the mime mapping covers any
// entry whose path is missing — the same two-step read as
// subtitleArtifactExtension.
func markdownArtifactExtension(content HistoryContent) string {
	if content.Type != "markdown" {
		return ""
	}
	switch strings.ToLower(filepath.Ext(content.Path)) {
	case ".md":
		return ".md"
	case ".fountain":
		return ".fountain"
	}
	switch content.MimeType {
	case "text/x-fountain":
		return ".fountain"
	case "text/markdown":
		return ".md"
	}
	return ""
}

// markdownExtensionForMime maps an attachment's declared mime onto its
// persisted extension — .fountain for the screenplay dialect's wire mime,
// .md for everything else. The composer sends text/x-fountain for .fountain
// files so the dialect survives persistence (unlike .markdown-vs-.md, where
// the mime cannot distinguish the spellings and everything normalizes .md).
func markdownExtensionForMime(mimeType string) string {
	if strings.ToLower(strings.TrimSpace(mimeType)) == "text/x-fountain" {
		return ".fountain"
	}
	return ".md"
}

// markdownFormatExtension maps a save format onto the artifact extension.
func markdownFormatExtension(format string) string {
	if format == document.FormatFountain {
		return ".fountain"
	}
	return ".md"
}

// markdownFormatLabel renders a format for the save summary ("saved as
// Markdown" / "saved as Fountain").
func markdownFormatLabel(format string) string {
	if format == document.FormatFountain {
		return "Fountain"
	}
	return "Markdown"
}

// markdownWordCount is the one fact the save path's summary turn states, kept
// in step with the frontend's markdownModel: whitespace-delimited fields.
func markdownWordCount(text string) int {
	return len(strings.Fields(text))
}

// writeMarkdownAttachment persists markdown bytes as a md_<hex>.md artifact —
// the identity the editor opens, the chat chips render, and the assets panel
// lists. Validation is loose (non-empty, valid UTF-8): unlike subtitles there
// is no format to sniff, and every attachment normalizes to the .md spelling
// because the data-URL mime (text/markdown) cannot distinguish .markdown.
func writeMarkdownAttachment(artifactsDir string, data []byte, extension string) (HistoryContent, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return HistoryContent{}, errors.New("markdown document is empty")
	}
	if !utf8.Valid(data) {
		return HistoryContent{}, errors.New("markdown document is not UTF-8 text")
	}
	artifactID := randomID("md")
	filename := artifactID + extension
	if err := os.WriteFile(filepath.Join(artifactsDir, filename), data, 0644); err != nil {
		return HistoryContent{}, err
	}
	return HistoryContent{
		Type:       "markdown",
		ArtifactID: artifactID,
		Path:       filepath.ToSlash(filepath.Join("artifacts", filename)),
		MimeType:   mediaTypeForExtension(extension),
	}, nil
}

// MarkdownSourceInfo is what the editor loads: the document text plus the
// identity the reply chips and assets panel need. Format names the dialect
// the artifact's extension carries (.md → "markdown", .fountain → "fountain")
// — the editor's preview, outline, and keyboard model dispatch on it, and it
// PINS the dialect: the editor presents as two distinct editors (Screenplay
// vs Markdown) and never converts between them. Unlike the subtitle resolve,
// there are no cues or server-computed warnings to carry — the text is the
// whole document, and the editor derives its review checklist from it.
type MarkdownSourceInfo struct {
	ConversationID    string `json:"conversationId"`
	ConversationTitle string `json:"conversationTitle,omitempty"`
	ArtifactID        string `json:"artifactId"`
	URL               string `json:"url"`
	MimeType          string `json:"mimeType,omitempty"`
	Format            string `json:"format"`
	Text              string `json:"text"`
	WordCount         int    `json:"wordCount"`
}

// resolveMarkdownContent finds the markdown content entry an editor open
// names, plus the conversation title for provenance labels. artifactID is
// exact; the entry must be a markdown artifact — plain .txt transcripts and
// subtitle files are not editor material.
func resolveMarkdownContent(storage ConfigStorage, conversationID, artifactID string) (*HistoryContent, string, error) {
	artifactID = strings.TrimSpace(artifactID)
	if artifactID == "" {
		return nil, "", errors.New("markdown artifact id is empty")
	}
	detail, err := getConversation(storage, conversationID)
	if err != nil {
		return nil, "", err
	}
	for i := len(detail.Turns) - 1; i >= 0; i-- {
		for j := range detail.Turns[i].Content {
			content := detail.Turns[i].Content[j]
			if content.ArtifactID == artifactID && markdownArtifactExtension(content) != "" {
				return &content, detail.Conversation.Title, nil
			}
		}
	}
	return nil, "", fmt.Errorf("no markdown artifact with id %q in this conversation", artifactID)
}

// ResolveMarkdownEditSource loads a markdown artifact into the editor: the
// text plus the identity the UI needs. Read-only — nothing here mutates the
// conversation, matching the editor's local-until-save model. When
// conversationID is empty (opening an uploaded ast_* document from a brand-new
// chat), libraryID scopes the lookup in the library store.
func (a *App) ResolveMarkdownEditSource(conversationID, artifactID, libraryID string) (MarkdownSourceInfo, error) {
	config, err := loadReadyConfig()
	if err != nil {
		return MarkdownSourceInfo{}, err
	}
	conversationID = strings.TrimSpace(conversationID)
	artifactID = strings.TrimSpace(artifactID)
	libraryID = strings.TrimSpace(libraryID)
	if conversationID != "" {
		content, title, err := resolveMarkdownContent(config.Storage, conversationID, artifactID)
		if err == nil {
			return markdownSourceForContent(config.Storage, conversationID, title, *content)
		}
		if strings.HasPrefix(artifactID, "ast_") {
			detail, detailErr := getConversation(config.Storage, conversationID)
			if detailErr != nil {
				return MarkdownSourceInfo{}, detailErr
			}
			libID, libErr := libraryIDForProjectID(config.Storage, detail.Conversation.ProjectID)
			if libErr != nil {
				return MarkdownSourceInfo{}, libErr
			}
			if libID != "" {
				uploadContent, _, uploadErr := resolveLibraryUploadContent(config.Storage, libID, artifactID, "markdown")
				if uploadErr != nil {
					return MarkdownSourceInfo{}, uploadErr
				}
				return markdownSourceForContent(config.Storage, conversationID, detail.Conversation.Title, uploadContent)
			}
		}
		return MarkdownSourceInfo{}, err
	}
	if libraryID == "" || !strings.HasPrefix(artifactID, "ast_") {
		return MarkdownSourceInfo{}, errors.New("markdown editing opens a conversation asset, and no conversation was given")
	}
	uploadContent, record, err := resolveLibraryUploadContent(config.Storage, libraryID, artifactID, "markdown")
	if err != nil {
		return MarkdownSourceInfo{}, err
	}
	return markdownSourceForContent(config.Storage, "", record.Name, uploadContent)
}

// loadMarkdownSource reads a conversation's markdown artifact (artifactID
// exact) into the editor's source shape — the one load the markdown editor
// and the document compare workspace share. A mention from another
// conversation resolves too: its entry rides this conversation's user turn
// under the original id with an absolute path.
func loadMarkdownSource(storage ConfigStorage, conversationID, artifactID string) (MarkdownSourceInfo, error) {
	content, title, err := resolveMarkdownContent(storage, conversationID, artifactID)
	if err != nil {
		return MarkdownSourceInfo{}, err
	}
	return markdownSourceForContent(storage, conversationID, title, *content)
}

// markdownSourceForContent reads an already-resolved markdown entry — the
// half of loadMarkdownSource a caller holding the conversation's detail
// (the compare tool's own id resolution) reuses without a second walk.
func markdownSourceForContent(storage ConfigStorage, conversationID, title string, content HistoryContent) (MarkdownSourceInfo, error) {
	path, err := contentArtifactPath(storage, conversationID, content)
	if err != nil {
		return MarkdownSourceInfo{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return MarkdownSourceInfo{}, fmt.Errorf("reading the markdown artifact failed: %w", err)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	info := MarkdownSourceInfo{
		ConversationID:    conversationID,
		ConversationTitle: title,
		ArtifactID:        content.ArtifactID,
		URL:               artifactPrefix + absPath,
		MimeType:          content.MimeType,
		Format:            documentFormatForExtension(markdownArtifactExtension(content)),
		Text:              string(data),
		WordCount:         markdownWordCount(string(data)),
	}
	return info, nil
}

// documentFormatForExtension names the editor dialect an artifact extension
// carries — the resolve path's Format value.
func documentFormatForExtension(extension string) string {
	if extension == ".fountain" {
		return document.FormatFountain
	}
	return document.FormatMarkdown
}

// SaveMarkdownEditRequest carries one commit of the editor's document back
// into its conversation — the same single door the subtitle editor has: a new
// md_ artifact plus a small assistant turn recording the edit. Format names
// the dialect the document saves as ("markdown" | "fountain", empty →
// markdown) — the artifact extension follows it, and the frontend always
// sends the source artifact's own format, so a save never changes the
// dialect. The source artifact is provenance for the turn's summary; the
// original file is never touched.
type SaveMarkdownEditRequest struct {
	ConversationID   string               `json:"conversationId"`
	SourceArtifactID string               `json:"sourceArtifactId,omitempty"`
	Format           string               `json:"format,omitempty"`
	Text             string               `json:"text"`
	Lifecycle        *EditorSaveLifecycle `json:"lifecycle,omitempty"`
}

// SaveMarkdownEditResult names what the save produced: the new artifact's
// identity (the reply chips, the assets panel, and a later editor open all
// read it) plus what was written — Format echoes the save's dialect, the
// Edits panel rows key their PDF/FDX actions on it.
type SaveMarkdownEditResult struct {
	ConversationID string `json:"conversationId"`
	ArtifactID     string `json:"artifactId"`
	URL            string `json:"url"`
	Format         string `json:"format"`
	WordCount      int    `json:"wordCount"`
}

// SaveMarkdownEdit commits the edited document to the conversation: the text
// lands as a fresh md_<hex>.md artifact and a short assistant turn records
// the edit (source, word count). When ConversationID is empty (editing an
// uploaded library document from a brand-new chat), openEditorSaveTarget
// births the host conversation from Lifecycle via editor_save.go. The editor's
// draft stays intact — every save is additive, mirroring how the other editors
// never overwrite their sources.
func (a *App) SaveMarkdownEdit(req SaveMarkdownEditRequest) (SaveMarkdownEditResult, error) {
	conversationID := strings.TrimSpace(req.ConversationID)
	if conversationID == "" && req.Lifecycle == nil {
		return SaveMarkdownEditResult{}, errors.New("saving a document to a conversation requires a conversation id")
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = document.FormatMarkdown
	}
	if format != document.FormatMarkdown && format != document.FormatFountain {
		return SaveMarkdownEditResult{}, fmt.Errorf(`document format must be "markdown" or "fountain", got %q`, req.Format)
	}

	config, err := loadReadyConfig()
	if err != nil {
		return SaveMarkdownEditResult{}, err
	}
	fallbackTitle := "Document"
	if format == document.FormatFountain {
		fallbackTitle = "Screenplay"
	}
	birthTitle := uploadRecordBirthTitle(config.Storage, req.Lifecycle, req.SourceArtifactID, fallbackTitle)
	target, err := a.openEditorSaveTarget(config, conversationID, birthTitle, req.Lifecycle)
	if err != nil {
		return SaveMarkdownEditResult{}, err
	}
	content, err := writeMarkdownAttachment(target.ArtifactsDir, []byte(req.Text), markdownFormatExtension(format))
	if err != nil {
		target.discard()
		return SaveMarkdownEditResult{}, err
	}
	source := strings.TrimSpace(req.SourceArtifactID)
	if source == "" {
		source = format
	}
	words := markdownWordCount(req.Text)
	nowText := time.Now().Format(time.RFC3339)
	summary := fmt.Sprintf("Edited document from %s · %d words · saved as %s", source, words, markdownFormatLabel(format))
	assistantTurn := buildChatAssistantTurn(target.ConversationID, target.TurnNumber, nowText, summary, "", "", "", "", 0, HarnessRun{}, "")
	assistantTurn.Content = append(assistantTurn.Content, content)

	if err := target.commit(assistantTurn, nowText); err != nil {
		target.discard()
		return SaveMarkdownEditResult{}, err
	}
	return SaveMarkdownEditResult{
		ConversationID: target.ConversationID,
		ArtifactID:     content.ArtifactID,
		URL:            target.artifactURL(content.Path),
		Format:         format,
		WordCount:      words,
	}, nil
}

// SaveMarkdown copies a markdown artifact to a user-chosen location — the
// document sibling of SaveTranscript: the same non-empty-text guard (there is
// no container magic to verify) and dialog ritual. The saved extension follows
// the artifact's own dialect (.md or .fountain, the SaveMarkdownEditRequest
// set), so a Fountain screenplay downloads as one.
func (a *App) SaveMarkdown(req SaveTranscriptRequest) (string, error) {
	sourcePath := strings.TrimSpace(req.Path)
	sourcePath = strings.TrimPrefix(sourcePath, artifactPrefix)
	if sourcePath == "" {
		return "", errors.New("markdown path is empty")
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return "", errors.New("markdown artifact is empty")
	}
	extension := strings.ToLower(filepath.Ext(sourcePath))
	if extension != ".md" && extension != ".fountain" {
		extension = ".md"
	}
	return a.saveArtifactDialog(data, req.SuggestedName, "atelier-document", extension, "Save document", []runtime.FileFilter{
		{DisplayName: "Document Files", Pattern: "*.md;*.fountain"},
		{DisplayName: "All Files", Pattern: "*.*"},
	})
}
