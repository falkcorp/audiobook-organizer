// file: internal/config/ai_head_capabilities.go
// guid: fb528f70-0df5-477c-b42b-292057e3f164

package config

import "slices"

// HEAD's AI capability registry, frozen at the F7-09 flip (stage 4a), when
// internal/aidispatch was deleted. The ai_endpoints rows this package still
// decodes and validates (the class-i codec M6 folds into the ai instances)
// tick these IDs, so the validator, M6's capability map and its pins need the
// list after the registry that owned it is gone. It is HEAD's, in HEAD's
// order, and must never change: books' live catalog is internal/books/aicaps.

// The ai_endpoints row protocols.
const (
	AIProtocolOpenAICompat  = "openai_compat"
	AIProtocolWhisperServer = "whisper_server"
	AIProtocolLocalProcess  = "local_process"
)

// The kinds and features a HEAD capability declares.
const (
	HEADAIKindChat    = "chat"
	HEADAIKindEmbed   = "embed"
	HEADAIKindWhisper = "whisper"

	HEADAIFeatureBatchAPI       = "batch_api"
	HEADAIFeatureVision         = "vision"
	HEADAIFeatureSharedFSPrefix = "shared_fs:"
)

// HEADAICapability is one capability HEAD's aidispatch registered.
type HEADAICapability struct {
	ID               string
	Kind             string
	RequiredFeatures []string
	OptionalFeatures []string
	Description      string
	DataSent         string
	TypicalRequest   string
}

// HEADAICapabilities returns HEAD's 13 capabilities in registration order. The
// slices are fresh on each call.
func HEADAICapabilities() []HEADAICapability {
	return []HEADAICapability{
		{ID: "llm.filename_parse", Kind: HEADAIKindChat,
			Description:    "Parse author, title, series and narrator out of audiobook filenames.",
			DataSent:       "Filenames and folder names only.",
			TypicalRequest: "1 filename (handler) or 8 filenames per batch (scan)."},
		{ID: "llm.audiobook_parse", Kind: HEADAIKindChat,
			Description:    "Parse one audiobook's metadata using its filename plus embedded tags as context.",
			DataSent:       "One filename and that file's embedded tag values.",
			TypicalRequest: "1 audiobook."},
		{ID: "llm.cover_art_vision", Kind: HEADAIKindChat, RequiredFeatures: []string{HEADAIFeatureVision},
			Description:    "Read title and author from cover art with a vision model.",
			DataSent:       "The full cover image, base64-encoded.",
			TypicalRequest: "1 image, up to several megabytes."},
		{ID: "llm.author_review", Kind: HEADAIKindChat,
			Description:    "Review candidate groups of duplicate author names.",
			DataSent:       "Author names, grouped.",
			TypicalRequest: "A few groups of author names."},
		{ID: "llm.author_discovery", Kind: HEADAIKindChat,
			Description:    "Discover duplicate authors in a list of author names.",
			DataSent:       "Lists of author names.",
			TypicalRequest: "One page of author names."},
		{ID: "llm.metadata_rerank", Kind: HEADAIKindChat,
			Description:    "Rerank metadata-source candidates for a book.",
			DataSent:       "The book's current metadata and the candidate records.",
			TypicalRequest: "Up to 25 candidates."},
		{ID: "llm.dedup_review", Kind: HEADAIKindChat, RequiredFeatures: []string{HEADAIFeatureBatchAPI},
			Description:    "LLM review of duplicate-book candidate pairs, submitted through a Batch API.",
			DataSent:       "Metadata for pairs of books, as a JSONL file.",
			TypicalRequest: "One JSONL file of book pairs."},
		{ID: "llm.author_dedup_batch", Kind: HEADAIKindChat, RequiredFeatures: []string{HEADAIFeatureBatchAPI},
			Description:    "Author dedup and author review submitted through a Batch API.",
			DataSent:       "Author names and groups, as a JSONL file.",
			TypicalRequest: "One JSONL file."},
		{ID: "llm.diagnostics", Kind: HEADAIKindChat, RequiredFeatures: []string{HEADAIFeatureBatchAPI},
			Description:    "Diagnostics analysis submitted through a Batch API.",
			DataSent:       "Library slices, log excerpts and operation records: the most sensitive data this program sends.",
			TypicalRequest: "One JSONL file."},
		{ID: "embed.text", Kind: HEADAIKindEmbed,
			Description:    "Embed text for similarity search and dedup. Failover only to endpoints with the same embedding model.",
			DataSent:       "Book titles, authors and descriptions as plain text.",
			TypicalRequest: "64 to 512 texts."},
		{ID: "embed.text_batch", Kind: HEADAIKindEmbed, RequiredFeatures: []string{HEADAIFeatureBatchAPI},
			Description:    "Embed text through a Batch API.",
			DataSent:       "Book titles, authors and descriptions, as a JSONL file.",
			TypicalRequest: "One JSONL file."},
		{ID: "transcribe.batch", Kind: HEADAIKindWhisper, OptionalFeatures: []string{HEADAIFeatureSharedFSPrefix + "<root_id>"},
			Description:    "Batch speech-to-text for the opening of audio files. The endpoint must also carry every whisper_requires label.",
			DataSent:       "WAV audio cut from library files. With shared_fs, no audio is sent: the endpoint reads files directly from the library mount.",
			TypicalRequest: "About 46 MB of WAV per request."},
		{ID: "transcribe.intro_clip", Kind: HEADAIKindWhisper, OptionalFeatures: []string{HEADAIFeatureSharedFSPrefix + "<root_id>"},
			Description:    "Transcribe the first 30 seconds of a single file.",
			DataSent:       "One WAV clip of about 1 MB. With shared_fs, no audio is sent: the endpoint reads files directly from the library mount.",
			TypicalRequest: "1 WAV of about 1 MB."},
	}
}

// IsHEADAICapability reports whether id is one of HEAD's capability IDs.
func IsHEADAICapability(id string) bool {
	return slices.ContainsFunc(HEADAICapabilities(), func(c HEADAICapability) bool { return c.ID == id })
}
