// file: internal/plugins/maintenance/extract_wav_clips.go
// version: 1.10.8
// guid: e1f2a3b4-c5d6-7890-abcd-ef1234567890
// last-edited: 2026-11-16

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/serverdecode"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// extractWAVClipsKind is rule R3: the native kind of maintenance.extract-wav-clips.
const extractWAVClipsKind tasks.Kind = "books.maintenance.extract-wav-clips"

const extractWAVPageSize = 500 // larger pages — pure I/O, no GPU wait

func (p *Plugin) extractWAVClipsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.extract-wav-clips",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Extract WAV clips for transcription cache",
		Description:     "Extracts the first 90 seconds of each book's first audio file and saves the result in {library}/.wav-cache/{hash}.wav. Also hashes the source file with the canonical book_files.file_hash digest (internal/filehash), persists it to BookFile.FileHash only when that row has none, and creates a content-stable hardlink so the transcription cache survives organize path changes.",
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.extract-wav-clips",
		Cancellable:     true,
		Timeout:         24 * time.Hour,
		ProgressTimeout: 10 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite},
		Run:             p.runExtractWAVClips,
	}
}

type extractWAVParams struct {
	SkipExisting *bool `json:"skip_existing,omitempty"` // default true
	// batch, set only by the per-batch child (F5-18h), confines the run to one
	// batch's books and the book_file rows its Subjects hold. Never decoded:
	// HEAD's shell and the whole-library parent leave it nil.
	batch *batchScope
}

// extractWAVNativeParams is extractWAVParams for the native run: the mode keys
// are accepted only to be refused (the run is Live-only; its mode comes from
// the start request).
type extractWAVNativeParams struct {
	SkipExisting *bool `json:"skip_existing,omitempty"`
	t6g4ModeKeys
}

// extractWAVResult is the run's tallies (HEAD logs them; the native run returns them).
type extractWAVResult struct {
	Extracted      int `json:"extracted"`
	Skipped        int `json:"skipped"`
	Failed         int `json:"failed"`
	HashFailed     int `json:"hash_failed"`
	HashMismatched int `json:"hash_mismatched"`
	ClipLinkFailed int `json:"clip_link_failed"`
	Total          int `json:"total"`
	// OutOfScope counts the books of a batch whose first audio file is not one
	// the child holds (the file set changed after the parent planned the batch):
	// they are left for the next run, never written. Always 0 outside a batch.
	OutOfScope int `json:"out_of_scope,omitempty"`
}

// extractWAVClipsEnv is what the core needs from its engine (rules R2 and R10).
type extractWAVClipsEnv struct {
	t6g4Base
}

// runExtractWAVClips is the v2 shell around runExtractWAVClipsCore (rule R2 item 2).
func (p *Plugin) runExtractWAVClips(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	if err := serverdecode.Check("maintenance.extract-wav-clips"); err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params extractWAVParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.extract-wav-clips: decode params: %w", err)
		}
	}
	_, err := p.runExtractWAVClipsCore(ctx, params, extractWAVClipsEnv{
		t6g4Base: t6g4HeadBase(reporter, true,
			headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}

// extractWAVClipsKind is the native shell (rule R2 item 3), and since F5-18h the
// PARENT of the per-batch children (batch_children.go). HEAD has no preview and
// the run writes book_files.file_hash, so it is a Live-only writer (rule R7); the
// parent itself writes nothing and HOLDS nothing (Subjects: batchParentHolds), and
// its children hold the writes, a batch at a time.
func (p *Plugin) extractWAVClipsKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(extractWAVClipsKind, tasks.TaskSpec[extractWAVNativeParams, extractWAVResult]{
		Title: "Extract WAV clips for transcription cache",
		Help:  "Extracts the first 90 seconds of each book's first audio file and saves the result in {library}/.wav-cache/{hash}.wav. Also hashes the source file with the canonical book_files.file_hash digest (internal/filehash), persists it to BookFile.FileHash only when that row has none, and creates a content-stable hardlink so the transcription cache survives organize path changes. The run itself writes nothing: it starts one child run per 100 books, one at a time, and each child holds only its own books.",
		// The Effects are HEAD's, unchanged: the executor starts a kind with no
		// declared writes in Live when the mode is omitted (core/internal/executor/
		// start.go:149-152) where a writer kind starts in Preview, which for this
		// Live-only kind is a refusal. So the declaration stays HEAD's and the
		// parent narrows what it HOLDS to nothing with Subjects; the writes happen
		// in the children, see extractWAVBatchKind.
		Effects:  tasks.Writes(t6g4Res(ops.ResBookFiles, ops.ResBooks, ops.ResMetadataCache, ops.ResIndexes, ops.ResFiles)...),
		Subjects: batchParentHolds,
		Perms:    taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// The batch child is all the sweep enqueues (batch_sweep.go newBatchHost).
		Enqueues: []tasks.Kind{extractWAVBatchChildKind},
		// ResumeContinue (HEAD is ResumeRestart with no checkpoint): the parent's
		// cursor, the child in flight and the rolled-up tallies are checkpointed
		// (batch_sweep.go), so a restart resumes at the cursor, and the kernel
		// only honours ErrContinueInPlace for a ResumeContinue kind.
		Resume:          tasks.ResumeContinue,
		Priority:        tasks.PriorityLow,
		ConcurrencyKey:  tasks.Key("books.maintenance.extract-wav-clips"),
		Timeout:         tasks.MaxTimeout,
		ProgressTimeout: 10 * time.Minute,
		Schedule:        sched,
		Ready:           []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in extractWAVNativeParams) (extractWAVResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return extractWAVResult{}, err
			}
			if err := t6g4RequireLive(rc); err != nil {
				return extractWAVResult{}, err
			}
			if err := serverdecode.Check("maintenance.extract-wav-clips"); err != nil {
				return extractWAVResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, false)
			if err != nil {
				return extractWAVResult{}, err
			}
			return p.extractWAVBatchParent(rc, base, in)
		},
	})
}

// runExtractWAVClipsCore is HEAD's body (rule R2 item 1) after the shell checked
// the decoder, resolved the store and decoded params: it reads books through
// env.Store and persists a file hash only through env.Writer.
func (p *Plugin) runExtractWAVClipsCore(ctx context.Context, params extractWAVParams, env extractWAVClipsEnv) (extractWAVResult, error) {
	store := env.Store
	skipExisting := params.SkipExisting == nil || *params.SkipExisting

	log := env.Logger()
	rootDir := store.RootDir()
	cacheDir := wavCacheDir(rootDir)

	if err := os.MkdirAll(cacheDir, 0o775); err != nil {
		return extractWAVResult{}, fmt.Errorf("create wav cache dir %s: %w", cacheDir, err)
	}

	var allIDs []string
	var owners map[string]string // nil outside a batch: every file is in scope
	if params.batch != nil {
		allIDs, owners = params.batch.bookIDs(), params.batch.fileOwners()
	} else {
		var err error
		if allIDs, err = store.ListBookIDs(); err != nil {
			return extractWAVResult{}, fmt.Errorf("list book ids: %w", err)
		}
	}
	total := len(allIDs)

	log.Info("extract-wav-clips: starting",
		"total_books", total, "cache_dir", cacheDir, "skip_existing", skipExisting)

	pages := chunkIDs(allIDs, extractWAVPageSize)

	// hashFailed and hashMismatched are counted separately from failed: clip
	// extraction can succeed while the identity write fails, and a summary that
	// folds those together reports "0 failed" for a run that wrote no hashes.
	var extracted, skipped, failed int
	var hashFailed, hashMismatched, clipLinkFailed, outOfScope int

	err := env.Each(ctx, len(pages), t6g4EachOpts{
		Concurrency:   1,
		Reason:        "pages run one at a time; each page already fans out introTranscribeFFWorkers ffmpeg workers, so the page loop adds none",
		ProgressTotal: len(pages),
		Label: func(i, t int) string {
			return fmt.Sprintf("Page %d/%d — %d extracted, %d skipped", i+1, t, extracted, skipped)
		},
	}, func(ctx context.Context, pageIdx int) error {
		ids := pages[pageIdx]
		sem := make(chan struct{}, introTranscribeFFWorkers)
		var mu sync.Mutex
		var wg sync.WaitGroup

		for _, bookID := range ids {
			b, gerr := store.GetBookByID(bookID)
			if gerr != nil || b == nil {
				continue
			}
			ref, _ := firstAudioFile(store, *b)
			src, cacheKey := ref.Path, ref.CacheKey
			if src == "" || cacheKey == "" {
				continue
			}
			// A batch child holds only the book and file rows its Subjects name. The file this
			// book's first audio file is now must be one of them, or the hash
			// write-back below would land on a row nothing holds.
			if owners != nil && ref.BookFileID != "" && !inScope(owners, bookID, ref.BookFileID) {
				outOfScope++
				continue
			}
			dest := cachedClipPath(cacheDir, cacheKey)

			if skipExisting {
				if _, statErr := os.Stat(dest); statErr == nil {
					mu.Lock()
					skipped++
					mu.Unlock()
					continue
				}
			}

			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()

				ffCmd := exec.CommandContext(ctx, "ffmpeg",
					"-y", "-i", src,
					"-t", "90",
					"-vn", "-ar", "16000", "-ac", "1", "-f", "wav",
					dest,
				)
				out, ferr := ffCmd.CombinedOutput()

				mu.Lock()
				defer mu.Unlock()

				if ferr != nil {
					log.Warn("extract-wav-clips: ffmpeg failed",
						"book_id", bookID, "file", src,
						"err", ferr, "output", strings.TrimSpace(string(out)))
					failed++
					return
				}

				extracted++

				// Hash the extracted WAV clip (small: 90s × 16kHz × 2B ≈ 2.9MB).
				wavHash, werr := hashFileSHA256(dest)
				if werr != nil {
					// Logged, not just blanked: an empty wav_sha256 in the
					// journal with no cause is unreadable six months on.
					log.Warn("extract-wav-clips: clip hash failed",
						"book_id", bookID, "clip", dest, "err", werr)
					wavHash = ""
				}

				// Content-addressed identity for the source file. See
				// persistCanonicalFileHash for why this must be the canonical
				// digest and why the write-back is when-missing only.
				srcHash, herr := persistCanonicalFileHash(env.Writer, cacheDir, ref, dest)
				if herr != nil {
					if errors.Is(herr, errClipLinkFailed) {
						// Degraded cache, not a lost hash: the identity
						// write-back already ran. Counted separately so a
						// filesystem that refuses hardlinks does not read as
						// data loss.
						log.Warn("extract-wav-clips: clip hardlink failed; cache not warmed, identity hash unaffected",
							"book_id", bookID, "file", src, "err", herr)
						clipLinkFailed++
					} else {
						log.Warn("extract-wav-clips: source hash/persist failed",
							"book_id", bookID, "file", src, "err", herr)
						hashFailed++
					}
				}

				// Free census for TODO-FILEHASH-REPAIR. This op recomputes the
				// canonical digest for every book it touches anyway, so a row
				// whose stored hash disagrees is positively identified as
				// corrupted at zero extra I/O. Do NOT write — repair must be a
				// deliberate op — but do COUNT: the repair task cannot be sized
				// without a number, and throwing the observation away here means
				// paying for the same full-library read a second time.
				if srcHash != "" && ref.StoredHash != "" && ref.StoredHash != srcHash {
					log.Warn("extract-wav-clips: stored file_hash disagrees with the canonical digest",
						"book_id", bookID, "book_file_id", ref.BookFileID,
						"stored", ref.StoredHash, "canonical", srcHash, "file", src)
					hashMismatched++
				}

				log.Info("extract-wav-clips: extracted",
					"book_id", bookID,
					"src_sha256", srcHash,
					"wav_sha256", wavHash,
					"file", src)
			})
		}
		wg.Wait()

		env.Progress(extracted+skipped, total,
			fmt.Sprintf("WAV clips: %d extracted, %d skipped (cached), %d failed, %d hash failed, %d hash mismatched, %d link failed",
				extracted, skipped, failed, hashFailed, hashMismatched, clipLinkFailed))
		return nil
	})
	res := extractWAVResult{
		Extracted: extracted, Skipped: skipped, Failed: failed, HashFailed: hashFailed,
		HashMismatched: hashMismatched, ClipLinkFailed: clipLinkFailed, Total: total, OutOfScope: outOfScope,
	}
	if err != nil {
		return res, err
	}

	log.Info("extract-wav-clips: complete",
		"extracted", extracted, "skipped", skipped, "failed", failed,
		"hash_failed", hashFailed, "hash_mismatched", hashMismatched,
		"clip_link_failed", clipLinkFailed, "total", total)
	env.Progress(1, 1,
		fmt.Sprintf("Done — %d extracted, %d already cached, %d failed, %d hash failed, %d hash mismatched, %d link failed",
			extracted, skipped, failed, hashFailed, hashMismatched, clipLinkFailed))
	return res, nil
}

// fileHashSetter is the narrow store surface persistCanonicalFileHash needs.
// Kept separate from the plugin's full store interface so the invariant below
// can be tested without a database.
type fileHashSetter interface {
	SetBookFileHash(id, hash string) error
}

// errClipLinkFailed marks a failure to hardlink the extracted clip under its
// content-addressed name. It is deliberately distinguishable from an identity
// write failure: a missing link only costs a future ffmpeg re-run, while a
// missing file_hash makes the book invisible to exact-file dedup.
var errClipLinkFailed = errors.New("clip hardlink failed")

// persistCanonicalFileHash computes ref.Path's identity digest, hardlinks the
// just-extracted clip under that content-addressed name, and writes the digest
// back to book_files.file_hash ONLY when the row has none. It returns the
// digest so the caller can log it.
//
// Two rules are load-bearing here, and this op previously broke both.
//
// 1. The digest MUST be filehash.BookFileHash. book_files.file_hash is an
// identity column: internal/dedup/collectors_exact.go emits SigExactFile at
// Confidence 1.0 — certainty — for two books sharing a value in it. This op
// used to write a plain whole-file SHA-256, which above 100 MB can never equal
// the digest the scanner and the backfill job write. Two byte-identical files
// then hash to two different strings and the collector simply never fires: no
// error, no log, just duplicates that are never found. The corrupted rows were
// exactly the >100 MB population the chunked strategy exists for.
//
// 2. The write-back MUST be when-missing only. It is what this op's
// Description has always promised and what the sibling
// internal/maintenance/jobs backfill_file_hashes.go job does (`if bf.FileHash
// != "" { continue }`). Clip extraction is a CONSUMER of file identity, not
// its owner; a row whose stored hash disagrees with the canonical digest is
// corrupted and needs a repair op that recomputes deliberately, not a silent
// overwrite as a side effect of caching a WAV.
func persistCanonicalFileHash(store fileHashSetter, cacheDir string, ref audioFileRef, clipPath string) (string, error) {
	srcHash, err := filehash.BookFileHash(ref.Path)
	if err != nil {
		return "", fmt.Errorf("hash source %s: %w", ref.Path, err)
	}
	if srcHash == "" {
		// Unreachable: BookFileHash returns a 64-char hex string on every
		// non-error path. Loud rather than a silent success, because as a
		// `return "", nil` the caller's `herr != nil` check would not fire and
		// an empty digest would be logged as though it were one.
		return "", fmt.Errorf("filehash returned an empty digest for %s", ref.Path)
	}

	// ORDER MATTERS: the identity write-back goes FIRST, the cache hardlink
	// second. An earlier draft had them the other way round and returned on a
	// link error — which meant that on any filesystem refusing hardlinks (EPERM
	// on SMB/FUSE, EXDEV across devices) every book took the early return and
	// SetBookFileHash was NEVER reached. An optimisation had become a gate on
	// the data-integrity write, and on exactly the filesystem class that
	// motivated surfacing link errors in the first place.
	if ref.BookFileID != "" && ref.StoredHash == "" {
		if err := store.SetBookFileHash(ref.BookFileID, srcHash); err != nil {
			return srcHash, fmt.Errorf("persist file hash for %s: %w", ref.BookFileID, err)
		}
	}

	// Hardlink the clip under its content-addressed name — zero extra disk
	// space, and it survives an organize rename because the name comes from
	// content, not location. Done even when the row already carries a DIFFERENT
	// hash (a row corrupted by an earlier run of this op): the link is free and
	// warms the cache for the name a repaired row will use.
	if ref.CacheKey != srcHash && clipPath != "" {
		if contentDest := cachedClipPath(cacheDir, srcHash); contentDest != "" {
			// Link unconditionally and forgive only ErrExist. The previous
			// os.Stat/IsNotExist gate was wrong twice: it is a TOCTOU against
			// the sibling workers in this same fan-out, and every non-ENOENT
			// stat error (EACCES, EIO, ELOOP) made IsNotExist false, so a
			// broken cache directory looked exactly like a warm cache. ErrExist
			// is the one error that means "another worker got here first";
			// anything else (EXDEV, EPERM on a mount that refuses hardlinks,
			// ENOSPC) means the content-addressed cache is not working and
			// every future run re-runs ffmpeg for this book.
			//
			// Wrapped in errClipLinkFailed so the caller can tell a degraded
			// cache (cosmetic, costs CPU later) from a failed identity write
			// (data integrity). Both are surfaced; only one is alarming.
			if lerr := os.Link(clipPath, contentDest); lerr != nil && !errors.Is(lerr, fs.ErrExist) {
				return srcHash, fmt.Errorf("%w: %s -> %s: %w", errClipLinkFailed, clipPath, contentDest, lerr)
			}
		}
	}

	return srcHash, nil
}

// hashFileSHA256 returns the hex-encoded SHA-256 digest of the file at path.
func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
