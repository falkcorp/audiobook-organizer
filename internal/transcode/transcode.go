// file: internal/transcode/transcode.go
// guid: f8a1b2c3-d4e5-6789-abcd-ef0123456789

package transcode

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// transcodeStore is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration: 2 methods. It was an
// inline anonymous interface of database.* embeds — 62 methods — repeated
// at 1 parameter, invisible to any line-oriented tool.
type transcodeStore interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// TranscodeOpts configures a transcode operation.
type TranscodeOpts struct {
	BookID       string
	OutputFormat string // "m4b" default
	Bitrate      int    // kbps, default 128
	KeepOriginal bool   // default true
}

// FindFFmpeg locates ffmpeg on the system PATH.
func FindFFmpeg() (string, error) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("ffmpeg not found on PATH: %w", err)
	}
	return path, nil
}

// FindFFprobe locates ffprobe on the system PATH.
func FindFFprobe() (string, error) {
	path, err := exec.LookPath("ffprobe")
	if err != nil {
		return "", fmt.Errorf("ffprobe not found on PATH: %w", err)
	}
	return path, nil
}

// CollectInputFiles gathers audio files for a book, in play order.
// If the book has files, those are used; otherwise the book's file_path is used.
func CollectInputFiles(book *database.Book, files []database.BookFile) ([]string, error) {
	if len(files) > 0 {
		// Play order: disc, track, then path as people read it (2 before 10).
		// Without the disc, a multi-disc book was joined as track 1 of every
		// disc, then track 2 of every disc.
		database.SortBookFilesForPlay(files)
		var paths []string
		for _, f := range files {
			if f.Missing {
				continue
			}
			if _, err := os.Stat(f.FilePath); err != nil {
				return nil, fmt.Errorf("book file not found: %s: %w", f.FilePath, err)
			}
			paths = append(paths, f.FilePath)
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("no active files found for book %s", book.ID)
		}
		return paths, nil
	}

	if book.FilePath == "" {
		return nil, fmt.Errorf("book %s has no file_path", book.ID)
	}
	if _, err := os.Stat(book.FilePath); err != nil {
		return nil, fmt.Errorf("book file not found: %s: %w", book.FilePath, err)
	}
	return []string{book.FilePath}, nil
}

// BuildConcatFile writes an ffmpeg concat demuxer file listing the input files.
// Returns the path to the temp file (caller must clean up).
func BuildConcatFile(inputFiles []string) (string, error) {
	f, err := os.CreateTemp("", "audiobook-concat-*.txt")
	if err != nil {
		return "", fmt.Errorf("failed to create concat file: %w", err)
	}
	for _, path := range inputFiles {
		// Escape single quotes for ffmpeg concat format
		escaped := strings.ReplaceAll(path, "'", "'\\''")
		if _, err := fmt.Fprintf(f, "file '%s'\n", escaped); err != nil {
			f.Close()
			os.Remove(f.Name())
			return "", fmt.Errorf("failed to write concat file: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// probeDuration returns the duration of an audio file in seconds using
// ffprobe. This is a thin wrapper over the shared
// audioutil.ProbeDurationSeconds (also used by internal/mediainfo and
// internal/fingerprint — see TODO item 20 / AP-3b); it used to parse ffprobe's
// JSON output directly, but that produced the same duration value as the
// shared plain-text probe, so the duplicate implementation was removed.
func probeDuration(ffprobePath, filePath string) (float64, error) {
	return audioutil.ProbeDurationSeconds(context.Background(), ffprobePath, filePath)
}

// BuildChapterMetadata probes each input file and generates an FFMetadata chapter file.
// Returns the path to the temp metadata file (caller must clean up).
func BuildChapterMetadata(inputFiles []string) (string, error) {
	ffprobePath, err := FindFFprobe()
	if err != nil {
		return "", err
	}
	return BuildChapterMetadataWithProber(inputFiles, func(path string) (float64, error) {
		return probeDuration(ffprobePath, path)
	})
}

// BuildChapterMetadataWithProber generates chapter metadata using a custom duration prober.
// This is useful for testing.
func BuildChapterMetadataWithProber(inputFiles []string, prober func(string) (float64, error)) (string, error) {
	f, err := os.CreateTemp("", "audiobook-chapters-*.txt")
	if err != nil {
		return "", fmt.Errorf("failed to create chapter file: %w", err)
	}

	if _, err := fmt.Fprintln(f, ";FFMETADATA1"); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}

	var offsetMs int64
	for i, path := range inputFiles {
		dur, err := prober(path)
		if err != nil {
			f.Close()
			os.Remove(f.Name())
			return "", err
		}
		durationMs := int64(dur * 1000)
		title := fmt.Sprintf("Chapter %d", i+1)

		if _, err := fmt.Fprintf(f, "\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=%s\n",
			offsetMs, offsetMs+durationMs, title); err != nil {
			f.Close()
			os.Remove(f.Name())
			return "", err
		}
		offsetMs += durationMs
	}

	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// plannedOutput is where a transcode of book, whose inputs are inputFiles,
// wants its output: beside the first input, named after the book's file, with
// the .m4b extension. publishOutput picks another name when it is taken.
func plannedOutput(book *database.Book, inputFiles []string) string {
	baseDir := filepath.Dir(inputFiles[0])
	baseName := strings.TrimSuffix(filepath.Base(book.FilePath), filepath.Ext(book.FilePath))
	if baseName == "" {
		baseName = book.Title
	}
	return filepath.Join(baseDir, baseName+".m4b")
}

// PlannedOutputPath is the path Transcode writes book's M4B to when that name is
// free, given its file rows. With IsOutputName it is what a re-run uses to
// recognise an output an interrupted earlier run already wrote and recorded.
func PlannedOutputPath(book *database.Book, files []database.BookFile) (string, error) {
	inputFiles, err := CollectInputFiles(book, append([]database.BookFile(nil), files...))
	if err != nil {
		return "", err
	}
	return plannedOutput(book, inputFiles), nil
}

// Transcode converts audio files for a book into a single M4B and returns its
// path. It never replaces an existing file, the book's own included: a book that
// already is the .m4b is re-encoded beside it (publishOutput).
func Transcode(ctx context.Context, opts TranscodeOpts, store transcodeStore, progress operations.ProgressReporter) (string, error) {
	ffmpegPath, err := FindFFmpeg()
	if err != nil {
		return "", err
	}

	if opts.OutputFormat == "" {
		opts.OutputFormat = "m4b"
	}
	if opts.Bitrate <= 0 {
		opts.Bitrate = 128
	}

	progress.UpdateProgress(0, 5, "Loading book data")

	book, err := store.GetBookByID(opts.BookID)
	if err != nil {
		return "", fmt.Errorf("failed to get book: %w", err)
	}

	// Get files for multi-file books
	bookFiles, filesErr := store.GetBookFiles(book.ID)
	if filesErr != nil {
		progress.Log("warn", fmt.Sprintf("Could not fetch book files: %v, falling back to book file path", filesErr), nil)
		bookFiles = nil
	} else {
		progress.Log("info", fmt.Sprintf("Found %d files for book %s", len(bookFiles), book.ID), nil)
	}

	inputFiles, err := CollectInputFiles(book, bookFiles)
	if err != nil {
		progress.Log("error", fmt.Sprintf("Failed to collect input files: %v", err), nil)
		return "", fmt.Errorf("failed to collect input files: %w", err)
	}

	multiFile := len(inputFiles) > 1
	progress.Log("info", fmt.Sprintf("Transcoding %d input file(s) to M4B", len(inputFiles)), nil)
	for i, f := range inputFiles {
		progress.Log("info", fmt.Sprintf("  Input %d: %s", i+1, f), nil)
	}

	outputPath := plannedOutput(book, inputFiles)
	outputDir := filepath.Dir(outputPath)
	removeLeftoverScratch(outputDir, book.ID)
	tmpOutput := scratchPath(outputDir, book.ID)

	// Track all temp files for cleanup on failure
	tempFiles := []string{tmpOutput}
	success := false
	defer func() {
		if !success {
			for _, f := range tempFiles {
				if err := os.Remove(f); err == nil {
					slog.Info("transcode cleaned up temp file", "file", f)
				}
			}
		}
	}()

	progress.UpdateProgress(1, 5, "Preparing transcode")

	var args []string

	// Compute total duration (microseconds) for progress reporting
	totalDurationUs := storedDurationUs(book, bookFiles)
	// Fallback: probe input files with ffprobe if we still have no duration
	if totalDurationUs == 0 {
		for _, f := range inputFiles {
			if dur := probeFileDuration(f); dur > 0 {
				totalDurationUs += dur
			}
		}
	}
	progress.Log("info", fmt.Sprintf("Total duration for progress: %d us (from %d files)", totalDurationUs, len(bookFiles)), nil)

	if multiFile {
		// Build concat file
		concatFile, err := BuildConcatFile(inputFiles)
		if err != nil {
			return "", err
		}
		defer os.Remove(concatFile)

		args = []string{
			"-y",
			"-f", "concat",
			"-safe", "0",
			"-i", concatFile,
			"-c:a", "aac",
			"-b:a", fmt.Sprintf("%dk", opts.Bitrate),
			"-movflags", "+faststart",
			"-progress", "pipe:1",
			tmpOutput,
		}
	} else {
		// Single file transcode
		args = []string{
			"-y",
			"-i", inputFiles[0],
			"-c:a", "aac",
			"-b:a", fmt.Sprintf("%dk", opts.Bitrate),
			"-movflags", "+faststart",
			"-progress", "pipe:1",
			tmpOutput,
		}
	}

	progress.UpdateProgress(2, 5, "Transcoding audio")
	progress.Log("info", fmt.Sprintf("Running ffmpeg: %s %s", ffmpegPath, strings.Join(args, " ")), nil)

	cmd := exec.CommandContext(ctx, ffmpegPath, args...)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("failed to start ffmpeg: %w", err)
	}

	// Capture stderr in background
	var stderrBuf strings.Builder
	go func() {
		scanner := bufio.NewScanner(stderrPipe)
		for scanner.Scan() {
			stderrBuf.WriteString(scanner.Text())
			stderrBuf.WriteString("\n")
		}
	}()

	// Parse stdout progress lines
	scanner := bufio.NewScanner(stdoutPipe)
	for scanner.Scan() {
		line := scanner.Text()
		if val, ok := strings.CutPrefix(line, "out_time_ms="); ok {
			if us, err := strconv.ParseInt(val, 10, 64); err == nil && totalDurationUs > 0 {
				pct := min(int(us*100/totalDurationUs), 100)
				progress.UpdateProgress(2, 5, fmt.Sprintf("Transcoding audio (%d%%)", pct))
			}
		}
	}

	if err := cmd.Wait(); err != nil {
		errMsg := fmt.Sprintf("ffmpeg transcode failed: %v", err)
		outputStr := stderrBuf.String()
		progress.Log("error", errMsg, &outputStr)
		return "", fmt.Errorf("ffmpeg transcode failed: %w\noutput: %s", err, outputStr)
	}
	progress.Log("info", "FFmpeg transcode completed successfully", nil)

	// Mux chapter metadata if multi-file
	if multiFile {
		progress.UpdateProgress(3, 5, "Adding chapter markers")

		chapterFile, err := BuildChapterMetadata(inputFiles)
		if err != nil {
			slog.Warn("transcode failed to build chapter metadata, skipping", "err", err)
		} else {
			defer os.Remove(chapterFile)

			chapteredOutput := tmpOutput + ".ch.m4b"
			tempFiles = append(tempFiles, chapteredOutput)
			chapterArgs := []string{
				"-y",
				"-i", tmpOutput,
				"-i", chapterFile,
				"-map_metadata", "1",
				"-map_chapters", "1",
				"-c", "copy",
				chapteredOutput,
			}
			chapterCmd := exec.CommandContext(ctx, ffmpegPath, chapterArgs...)
			chOut, err := chapterCmd.CombinedOutput()
			if err != nil {
				slog.Warn("transcode chapter muxing failed, using unchaptered output", "err", err, "ffmpegOutput", string(chOut))
			} else {
				os.Remove(tmpOutput)
				tmpOutput = chapteredOutput
			}
		}
	}

	progress.UpdateProgress(4, 5, "Finalizing")

	// Embed cover art if available
	if book.CoverURL != nil && *book.CoverURL != "" {
		coverPath := *book.CoverURL
		if _, err := os.Stat(coverPath); err == nil {
			coverOutput := tmpOutput + ".cover.m4b"
			tempFiles = append(tempFiles, coverOutput)
			coverArgs := []string{
				"-y",
				"-i", tmpOutput,
				"-i", coverPath,
				"-map", "0", "-map", "1",
				"-c", "copy",
				"-disposition:v:0", "attached_pic",
				"-movflags", "+faststart",
				coverOutput,
			}
			coverCmd := exec.CommandContext(ctx, ffmpegPath, coverArgs...)
			if coverOut, err := coverCmd.CombinedOutput(); err != nil {
				slog.Warn("transcode cover art embedding failed", "err", err, "ffmpegOutput", string(coverOut))
			} else {
				os.Remove(tmpOutput)
				tmpOutput = coverOutput
			}
		}
	}

	// The output becomes the book's main version. ffmpeg exits 0 for an input it
	// could decode only partly, so what came out is measured against what went in.
	if err := checkAudioKept(ctx, inputFiles, tmpOutput); err != nil {
		progress.Log("error", fmt.Sprintf("The new file was not kept: %v", err), nil)
		return "", err
	}

	published, err := publishOutput(tmpOutput, outputPath)
	if err != nil {
		return "", fmt.Errorf("failed to finalize output file: %w", err)
	}
	if published != outputPath {
		progress.Log("info", fmt.Sprintf("%s already exists and was kept; the output is %s", outputPath, published), nil)
	}
	outputPath = published

	success = true
	progress.UpdateProgress(5, 5, "Complete")
	progress.Log("info", fmt.Sprintf("Transcode complete: %s → %s", book.FilePath, outputPath), nil)

	slog.Info("transcode completed", "book", book.FilePath, "outputPath", outputPath)
	return outputPath, nil
}

// probeFileDuration uses ffprobe to get a file's duration in microseconds.
// Thin wrapper over the shared audioutil.ProbeDurationSeconds (see
// probeDuration above and TODO item 20 / AP-3b) — converts the shared
// seconds-float result to this call site's historical microsecond-int64
// return, and preserves the original best-effort "0 on any failure" contract
// (no error is surfaced; callers treat 0 as "could not determine").
func probeFileDuration(filePath string) int64 {
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0
	}
	seconds, err := audioutil.ProbeDurationSeconds(context.Background(), ffprobePath, filePath)
	if err != nil {
		return 0
	}
	return int64(seconds * 1_000_000)
}

// CleanupStaleTempFiles removes transcode temp files older than maxAge from the given directory tree.
// With dryRun it only counts the files a live run would remove and deletes none.
// It is called hourly by the maintenance.temp-file-cleanup op (import_paths_only)
// to catch orphans from crashed transcodes.
//
// `app` names the application-owned directories that must not be swept, and is
// REQUIRED for the reason pathutil.AppDirs documents: this function DELETES,
// and an omitted-by-default parameter reproduces the bug silently at the next
// new call site. rootDir here is an import path (see
// internal/plugins/maintenance/cleanup.go), which is a walk root in its own right -- an app
// directory configured inside one is reached exactly the same way it is under
// the library root, and ShouldSkipDir's root exemption keeps an import path
// that IS an app directory fully walked.
//
// transcode does not import internal/config; its caller already holds one and
// builds the value with appdirs.Current().
func CleanupStaleTempFiles(rootDir string, app pathutil.AppDirs, maxAge time.Duration, dryRun bool) int {
	cleaned := 0
	_ = filepath.Walk(rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			// Prune the whole subtree: SkipDir also avoids descending into
			// multi-GB backup archives and an embedded OpenLibrary database,
			// neither of which can hold a transcode temp file.
			if pathutil.ShouldSkipDir(rootDir, path, app) {
				return filepath.SkipDir
			}
			return nil
		}
		name := info.Name()
		if strings.Contains(name, "-transcode.tmp") || strings.HasSuffix(name, ".ch.m4b") {
			if time.Since(info.ModTime()) > maxAge {
				if dryRun {
					// Preview: count what a live run would remove, touch nothing.
					cleaned++
					return nil
				}
				if err := os.Remove(path); err == nil {
					slog.Info("transcode cleaned up stale temp file", "path", path, "age", time.Since(info.ModTime()).Round(time.Minute))
					cleaned++
				}
			}
		}
		return nil
	})
	return cleaned
}

// storedDurationUs is the book's length in microseconds from the durations on record
// (whole seconds on both the files and the book), or 0 when none is known. The files'
// sum wins over the book's own duration.
func storedDurationUs(book *database.Book, files []database.BookFile) int64 {
	var sec int64
	for _, f := range files {
		if s, ok := f.DurationSec(); ok {
			sec += int64(s)
		}
	}
	if sec == 0 && book.Duration != nil && *book.Duration > 0 {
		sec = int64(*book.Duration)
	}
	return sec * 1_000_000
}
