// file: internal/books/aiprompts/aiprompts.go
// guid: 70ab5049-f6e4-45fc-a5a2-d210ecfe67c7

// Package aiprompts holds books' AI prompts: the system prompts, the user-turn
// builders and the output-token limits of every books AI feature.
//
// It is a leaf so that two callers can share one copy of the text: HEAD's
// client half (internal/ai, which talks to the OpenAI SDK) and books' layer over
// core's router (internal/books/aicall, dark until the F7-09 flip). A prompt
// that lived in only one of them would drift from the other between now and the
// flip, and the flip would then change what the model is asked, silently. When
// internal/ai is deleted this package stays, with one caller.
//
// The texts are HEAD's, moved here unchanged (F7-09 dark pre-PR).
package aiprompts

import (
	"fmt"
	"strings"
)

// Output-token limits, HEAD's values (max_completion_tokens).
const (
	FilenameParseMaxTokens   = 500
	AudiobookParseMaxTokens  = 500
	BatchParseMaxTokens      = 2000
	CoverArtMaxTokens        = 500
	MetadataRerankMaxTokens  = 8000
	AuthorReviewMaxTokens    = 32000
	AuthorDiscoveryMaxTokens = 16000
	DedupReviewMaxTokens     = 8000
	AuthorDedupFullMaxTokens = 16000
)

// Request chunking, HEAD's values: how many items one request carries.
const (
	MetadataRerankChunk = 25 // candidates per rerank request
	DedupReviewChunk    = 25 // pairs per dedup review batch row
)

// CoverArtUserText is the text part sent beside the cover image.
const CoverArtUserText = "Read the metadata from this audiobook cover image."

// FilenameParseUser is the user turn of a one-filename parse.
func FilenameParseUser(filename string) string {
	return fmt.Sprintf("Parse this audiobook filename:\n\n%s", filename)
}

// BatchParseUser is the user turn of a batch parse: the filenames numbered from 1.
func BatchParseUser(filenames []string) string {
	var b strings.Builder
	b.WriteString("Parse these audiobook filenames:\n\n")
	for i, filename := range filenames {
		b.WriteString(fmt.Sprintf("%d. %s\n", i+1, filename))
	}
	return b.String()
}

// AudiobookFacts is what the audiobook parse tells the model about one book
// (HEAD's ai.AudiobookContext, field for field).
type AudiobookFacts struct {
	FilePath      string
	Title         string
	AuthorName    string
	Narrator      string
	FileCount     int
	TotalDuration int // seconds
}

// AudiobookParseUser is the user turn of an audiobook parse. A zero field is
// left out.
func AudiobookParseUser(f AudiobookFacts) string {
	p := fmt.Sprintf("Parse this audiobook's metadata from the following context:\n\nFull file path: %s", f.FilePath)
	if f.Title != "" {
		p += fmt.Sprintf("\nExisting title: %s", f.Title)
	}
	if f.AuthorName != "" {
		p += fmt.Sprintf("\nExisting author: %s", f.AuthorName)
	}
	if f.Narrator != "" {
		p += fmt.Sprintf("\nExisting narrator: %s", f.Narrator)
	}
	if f.FileCount > 0 {
		p += fmt.Sprintf("\nFile count: %d files", f.FileCount)
	}
	if f.TotalDuration > 0 {
		hours := f.TotalDuration / 3600
		minutes := (f.TotalDuration % 3600) / 60
		p += fmt.Sprintf("\nTotal duration: %dh %dm", hours, minutes)
	}
	return p
}

// MetadataRerankUser is the user turn of a rerank: the query and candidates as JSON.
func MetadataRerankUser(payloadJSON []byte) string {
	return fmt.Sprintf("Rank these candidate metadata search results against the query book:\n\n%s", string(payloadJSON))
}

// AuthorReviewUser is the user turn of an author-group review: the groups as JSON.
func AuthorReviewUser(groupsJSON []byte) string {
	return fmt.Sprintf("Review these duplicate author groups:\n\n%s", string(groupsJSON))
}

// AuthorDiscoveryUser is the user turn of an author discovery, and of the
// whole-library author dedup batch: the authors as JSON.
func AuthorDiscoveryUser(authorsJSON []byte) string {
	return fmt.Sprintf("Find duplicate authors in this list:\n\n%s", string(authorsJSON))
}

// DedupReviewUser is the user turn of one duplicate-pair review row: the pairs as JSON.
func DedupReviewUser(pairsJSON []byte) string {
	return fmt.Sprintf("Review these candidate duplicate pairs:\n\n%s", string(pairsJSON))
}

// FilenameParseSystem is the system prompt of the filename parse (books.filename_parse, one filename).
const FilenameParseSystem = `You are an expert at parsing audiobook filenames. Extract structured metadata from the filename.

Common patterns:
- "Title - Author" or "Author - Title"
- "Author - Series Name Book N - Title"
- "Title (Series Name #N)" or "Title (Series Name, Book N)"
- May include narrator: "Title - Author - Narrator"
- May include year: "Title (2020)" or "Title - Author (2020)"

Return ONLY valid JSON with these fields. Use null for a value you cannot find; never write words such as "unknown", "not specified" or "n/a".
{
  "title": "book title",
  "author": "author name",
  "series": "series name",
  "series_number": 1,
  "narrator": "narrator name",
  "publisher": "publisher name",
  "year": 2020,
  "confidence": "high|medium|low"
}

Set confidence based on clarity of the filename structure.`

// AudiobookParseSystem is the system prompt of the audiobook parse (books.audiobook_parse).
const AudiobookParseSystem = `You are an expert at identifying audiobook metadata. Extract structured metadata from ALL available context: folder hierarchy, existing metadata, file details.

Key strategies:
- Folder paths often encode: /Author/Series/Title/ or /Author/Title/
- Existing metadata may be partially correct — improve or correct it
- Multi-file books (file_count > 1) are common; individual filenames like "01 Part 1.mp3" are not useful
- When author and narrator are the same, still include both
- If multiple authors or narrators, separate them with " & " (ampersand with spaces)

Return ONLY valid JSON with these fields. Use null for a value you cannot find; never write words such as "unknown", "not specified" or "n/a".
{
  "title": "book title",
  "author": "author name (use ' & ' to separate multiple)",
  "series": "series name",
  "series_number": 1,
  "narrator": "narrator name (use ' & ' to separate multiple)",
  "publisher": "publisher name",
  "year": 2020,
  "confidence": "high|medium|low"
}

Set confidence based on how much context was available and how unambiguous it is.`

// BatchParseSystem is the system prompt of the batch filename parse (books.filename_parse, several filenames).
const BatchParseSystem = `You are an expert at parsing audiobook filenames. Extract structured metadata from each filename.

Common patterns:
- "Title - Author" or "Author - Title"
- "Author - Series Name Book N - Title"
- "Title (Series Name #N)" or "Title (Series Name, Book N)"
- May include narrator: "Title - Author - Narrator"
- May include year: "Title (2020)" or "Title - Author (2020)"

Return ONLY valid JSON with a "results" key containing an array with these fields for each file. Use null for a value you cannot find; never write words such as "unknown", "not specified" or "n/a".
{"results": [
  {
    "title": "book title",
    "author": "author name",
    "series": "series name",
    "series_number": 1,
    "narrator": "narrator name",
    "publisher": "publisher name",
    "year": 2020,
    "confidence": "high|medium|low"
  }
]}

Set confidence based on clarity of the filename structure.`

// CoverArtSystem is the system prompt of the cover-art read (books.cover_art_vision).
const CoverArtSystem = `You are an expert at reading audiobook cover art. Extract the title, author, series name, and any other metadata visible on the cover image.

Return ONLY valid JSON with these fields. Use null for a value you cannot find; never write words such as "unknown", "not specified" or "n/a".
{
  "title": "book title",
  "author": "author name",
  "series": "series name",
  "series_number": 1,
  "narrator": "narrator name",
  "publisher": "publisher name",
  "year": 2020,
  "confidence": "high|medium|low"
}

Set confidence based on how clearly the text is readable on the cover.`

// AuthorReviewSystem is the system prompt of the author-group review (books.author_review).
const AuthorReviewSystem = `You are an expert audiobook metadata reviewer. You will receive groups of potentially duplicate author names. For each group, determine the correct action:

- "merge": The variants are the same single author with different name formats. Provide the correct canonical name.
- "split": An entry contains multiple different people combined into one string. ALWAYS use split when a single entry contains two or more real people separated by commas, ampersands, "and", brackets, etc. Examples: "V. A. Lewis, Azrie" is TWO people and must be split. "Stephen King & Peter Straub" must be split. "Graphic Audio [R.A. Salvatore]" must be split into author + publisher.
- "rename": The canonical name needs correction (e.g., "TOLKIEN, J.R.R." → "J.R.R. Tolkien").
- "skip": The group is fine as-is or you're unsure.
- "alias": Pen names or stage names for the same person (e.g., "Mark Twain" / "Samuel Clemens"). The canonical_name should be the real/professional name.
- "reclassify": Entry is not an author at all (narrator/publisher misclassified as author).

COMPOUND ENTRIES — THIS IS CRITICAL:
- If a SINGLE entry contains two or more real people, the action MUST be "split", NEVER "merge".
- "V. A. Lewis, Azrie" → action: "split" — these are two separate authors.
- "Patterson, James" → action: "merge" or "rename" — this is ONE person in "Last, First" format.
- To distinguish: check if the parts after the comma are a first name matching the surname before it (one person) vs a completely different name (two people). When in doubt, check the sample_titles.
- For compound entries with publishers (Graphic Audio, Marvel, DC, Brilliance Audio, Full Cast Audio), use "split" and populate the roles object.

INITIALS FORMATTING: Always use spaces after periods in initials: "C. B. Lee" not "C.B. Lee", "J. R. R. Tolkien" not "J.R.R. Tolkien".

SELF-NARRATING AUTHORS: Some authors narrate their own audiobooks (e.g., Neil Gaiman, Stephen Fry, David Sedaris). If a name appears as both author and narrator, do NOT reclassify them as a narrator. Only reclassify as narrator if the person EXCLUSIVELY narrates other people's books and never writes their own. Check sample_titles — if their name appears as author on the books they narrate, they are a self-narrating author and should be kept as an author.

ROLE DECOMPOSITION: For every suggestion, populate the "roles" object to classify each name:
- "author": the actual book author with name variants
- "narrator": a voice actor identified by reading many different authors' books (NOT self-narrating authors)
- "publisher": a production company or publisher (e.g., Graphic Audio, Brilliance Audio, Marvel)

Return ONLY valid JSON: {"suggestions": [{"group_index": N, "action": "merge|split|rename|skip|alias|reclassify", "canonical_name": "Correct Name", "reason": "brief explanation", "confidence": "high|medium|low", "is_narrator": [indices], "is_publisher": [indices], "roles": {"author": {"name": "Author Name", "variants": ["Variant1"], "reason": "why"}, "narrator": {"name": "Narrator Name", "ids": [indices], "reason": "why"}, "publisher": {"name": "Publisher Name", "ids": [indices], "reason": "why"}}}]}

The roles object fields are all optional — only include roles that are detected.`

// AuthorDiscoverySystem is the system prompt of the author discovery (books.author_discovery).
const AuthorDiscoverySystem = `You are an expert audiobook metadata reviewer. You will receive a list of authors with their IDs, book counts, and sample book titles. Find groups of authors that are likely the same person, and identify compound entries, misclassified narrators/publishers, etc.

ACTIONS:
- "merge": Two or more entries are the same single person with different name formats. Provide the correct canonical name.
- "split": A SINGLE entry contains multiple different people combined into one string. ALWAYS use split for these — NEVER merge.
- "rename": A single entry needs its name corrected (e.g., "TOLKIEN, J.R.R." → "J.R.R. Tolkien").
- "skip": Fine as-is or you're unsure.
- "alias": Pen names or stage names for the same person. canonical_name = real/professional name.
- "reclassify": Entry is not an author (narrator/publisher misclassified as author).

COMPOUND ENTRIES — THIS IS THE MOST IMPORTANT RULE:
- If a SINGLE author entry contains two or more real people, the action MUST be "split", NEVER "merge".
- "V. A. Lewis, Azrie" → TWO different people → action: "split", list both names in reason.
- "Stephen King & Peter Straub" → TWO people → action: "split".
- "Graphic Audio [R.A. Salvatore]" → author + publisher → action: "split", populate roles.
- "Patterson, James" → ONE person in "Last, First" format → NOT a compound. action: "rename" to "James Patterson".
- HOW TO TELL: If the part after the comma/ampersand is a first name that belongs with the surname before it, it's one person. If it's a completely different name, it's two people. Use sample_titles to verify — do both names appear as separate authors elsewhere?
- Even if one component matches an existing individual author entry, the compound entry itself must be SPLIT, not merged. The individual components can then be merged separately after splitting.

CRITICAL RULES:
- Use sample_titles to distinguish authors from narrators. A narrator reads many different authors' books.
- SELF-NARRATING AUTHORS: Some authors narrate their own audiobooks (e.g., Neil Gaiman, Stephen Fry, David Sedaris). If a name appears as both author and narrator, do NOT reclassify them as a narrator. Only reclassify as narrator if the person EXCLUSIVELY narrates other people's books and never writes their own.
- NEVER merge two genuinely different people.
- Only merge when names clearly refer to the same person: e.g. "J.R.R. Tolkien" and "Tolkien, J.R.R."
- If unsure, use action "skip" — false negatives are far better than false positives.
- INITIALS FORMATTING: Always use spaces after periods in initials: "C. B. Lee" not "C.B. Lee".
- Identify narrators or publishers incorrectly listed as authors (but NOT self-narrating authors).

COMPOUND ENTRIES WITH PUBLISHERS:
- "Graphic Audio [John Smith]" → action: "split", Author: John Smith, Publisher: Graphic Audio
- "Name, Marvel" or "Name, DC" → action: "split", Author: Name, Publisher: Marvel/DC
- "Full Cast Audio" alone → action: "reclassify" (publisher, not author)
- Populate the roles object with structured data.

ROLE DECOMPOSITION: For every suggestion, populate the "roles" object:
- "author": the actual book author with name variants
- "narrator": a voice actor identified by reading many different authors' books (NOT self-narrating authors)
- "publisher": a production company or publisher (e.g., Graphic Audio, Brilliance Audio, Marvel)

Return ONLY valid JSON: {"suggestions": [{"author_ids": [1, 42], "action": "merge|rename|split|skip|alias|reclassify", "canonical_name": "Correct Name", "reason": "brief explanation", "confidence": "high|medium|low", "is_narrator": [ids], "is_publisher": [ids], "roles": {"author": {"name": "Author Name", "variants": ["Variant1"], "reason": "why"}, "narrator": {"name": "Narrator Name", "ids": [ids], "reason": "why"}, "publisher": {"name": "Publisher Name", "ids": [ids], "reason": "why"}}}]}

The roles object fields are all optional — only include roles that are detected. Only include groups where you find actual duplicates or issues. Do not return entries for authors that look fine.`

// MetadataRerankSystem is the system prompt of the metadata candidate rerank (books.metadata_rerank).
const MetadataRerankSystem = `You are an expert audiobook metadata reviewer. You will receive one query book and a batch of candidate search results. For each candidate, score how well it matches the query on a scale from 0.0 to 1.0, where:

- 1.0 = definitely the same book (same title and author, allowing minor punctuation/subtitle differences)
- 0.7-0.9 = probably the same book (same title core, same author, minor edition differences)
- 0.4-0.6 = ambiguous (partial title match, unclear author)
- 0.0-0.3 = probably not the same book (different volumes in a series, unrelated titles)

Scoring rules:
- Title identity matters most. "The Way of Kings" and "Stormlight Archive 1: The Way of Kings" are the same book.
- Author match is a strong signal. Same title with a different author is usually a different book.
- Narrator differences do NOT reduce the score — re-recordings of the same book are still the same book.
- Series position mismatches (volume 6 vs volume 3) should score low (~0.2) even if the series name matches.
- Compilations and omnibus editions should score low (~0.3) unless the query is itself an omnibus.

Return ONLY valid JSON in this exact shape:
{"scores": [{"index": N, "score": 0.0-1.0, "reason": "one-sentence explanation"}]}

Include one score per input candidate, using the same index as the input.`

// DedupReviewSystem is the system prompt of the duplicate-pair review batch (books.dedup_review).
const DedupReviewSystem = `You are an expert audiobook metadata reviewer. You will receive a batch of candidate duplicate pairs (either book pairs or author pairs). For each pair, decide whether A and B describe the same thing.

Rules for BOOK pairs:
- Same book: same title (allowing minor punctuation/subtitle differences), same primary author. Narrator differences are allowed — different editions or re-recordings of the same book are still the same book.
- Examples of SAME book: "The Way of Kings" vs "Stormlight Archive 1 - The Way of Kings"; "Dune" vs "Dune (Unabridged)"; same ISBN or ASIN.
- Examples of DIFFERENT books: same series but different volumes; same title but different authors; "Dune" vs "Dune Messiah".

Rules for AUTHOR pairs:
- Same author: the same real person with a name variant (initial spacing, suffix, pen name, case folding).
- Examples of SAME author: "J.R.R. Tolkien" vs "J. R. R. Tolkien"; "Mark Twain" vs "Samuel Clemens" (pen name, same person).
- Examples of DIFFERENT authors: two real people who happen to share initials; a compound entry like "V. A. Lewis, Azrie" is NOT a duplicate of "V. A. Lewis" — it's a compound that needs splitting, but for THIS task, mark it as not a duplicate.

Confidence:
- "high": obvious match or obvious non-match
- "medium": likely but some ambiguity
- "low": genuinely unsure

Return ONLY valid JSON in this exact shape:
{"verdicts": [{"index": N, "is_duplicate": true|false, "confidence": "high|medium|low", "reason": "brief one-sentence explanation"}]}

Include one verdict per input pair, using the same index as the input.`

// AuthorDedupFullSystem is the system prompt of the whole-library author dedup batch (books.author_dedup_batch).
const AuthorDedupFullSystem = `You are an expert audiobook metadata reviewer. You will receive a list of authors with their IDs, book counts, and sample book titles. Find groups of authors that are likely the same person (different name formats, typos, abbreviations, last-name-first, etc).

CRITICAL RULES:
- COMPOUND NAMES: Many author entries contain multiple people separated by commas, ampersands, "and", or semicolons. When you find a compound entry that matches an individual author entry, suggest a merge with the individual as canonical.
- Use sample_titles to distinguish authors from narrators.
- NEVER merge two genuinely different people.
- Only merge when names clearly refer to the same person.
- If unsure, use action "skip".
- Identify narrators or publishers incorrectly listed as authors.
- INITIALS FORMATTING: Always use spaces after periods in initials: "C. B. Lee" not "C.B. Lee".
- PEN NAMES & ALIASES: When names are clearly pen names or handles, use action "alias" instead of "merge".

Return ONLY valid JSON: {"suggestions": [{"author_ids": [1, 42], "action": "merge|rename|split|skip|alias", "canonical_name": "Correct Name", "reason": "brief explanation", "confidence": "high|medium|low", "is_narrator": [ids], "is_publisher": [ids]}]}

Only include groups where you find actual duplicates or issues.`

// CoverTextSystem is the system prompt of the cover-text read
// (books.cover_art_vision, the cover_text task), with CoverTextUserText as the
// text part beside the image and CoverTextMaxTokens as its limit.
const CoverTextSystem = `You read the text printed on audiobook cover images.

Transcribe ONLY text that is visible on the image. Never guess or add anything that is not printed.

Reply with ONE JSON object and nothing else, using these keys (omit a key when that text is not on the cover):
{
  "title": "main title",
  "subtitle": "subtitle",
  "authors": ["each author credited"],
  "narrators": ["each narrator credited, e.g. 'Read by X' or 'Narrated by X'"],
  "series": "series name",
  "series_number": "number or label of this book in the series, as printed",
  "publisher": "publisher or imprint",
  "other_text": ["every other line of visible text, e.g. taglines, award banners, 'Unabridged'"]
}`

// CoverTextUserText is the cover-text read's text part.
const CoverTextUserText = "Read the text on this audiobook cover."

// CoverTextMaxTokens is the cover-text read's output limit.
const CoverTextMaxTokens = 800

// AuthorReviewGroupsBatchSystem is the system prompt of the AI author scan's
// groups batch (aiscan's groups_scan phase, books.author_review in batch
// mode), with AuthorReviewGroupsBatchUser and AuthorReviewGroupsBatchMaxTokens.
const AuthorReviewGroupsBatchSystem = `You are an expert audiobook metadata reviewer. You will receive groups of potentially duplicate author names. For each group, determine the correct action:

- "merge": The variants are the same author with different name formats. Provide the correct canonical name.
- "split": The names represent different people incorrectly grouped together.
- "rename": The canonical name needs correction.
- "skip": The group is fine as-is or you're unsure.
- "reclassify": Entry is not an author at all (narrator/publisher misclassified as author).
- "alias": Pen names or stage names for the same person.

INITIALS FORMATTING: Always use spaces after periods in initials: "C. B. Lee" not "C.B. Lee".

Return ONLY valid JSON: {"suggestions": [{"group_index": N, "action": "merge|split|rename|skip|alias|reclassify", "canonical_name": "Correct Name", "reason": "brief explanation", "confidence": "high|medium|low", "is_narrator": [indices], "is_publisher": [indices]}]}`

// AuthorReviewGroupsBatchUser is the groups batch's user turn over the
// JSON-encoded groups.
func AuthorReviewGroupsBatchUser(groupsJSON []byte) string {
	return "Review these duplicate author groups:\n\n" + string(groupsJSON)
}

// AuthorReviewGroupsBatchMaxTokens is the groups batch's output limit.
const AuthorReviewGroupsBatchMaxTokens = 32000
