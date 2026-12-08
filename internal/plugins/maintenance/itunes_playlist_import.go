// file: internal/plugins/maintenance/itunes_playlist_import.go
// version: 1.6.3
// guid: 7c4e91a3-58bd-42f6-9e0a-1d6b3f8c25e4
// last-edited: 2026-11-14

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/itunes"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// iTunes smart-playlist import (spec 3.4 task 5).
//
// The importer itself has existed and been tested since PlaylistSync v2.0 —
// it was simply never called. `MigrateSmartPlaylists` and `PushDirty` had ZERO
// non-test callers, so no dynamic playlist was ever imported and none pushed.
// That produced no error and no failed op, because there was no op. This file
// is the missing invocation.
//
// READ-ONLY with respect to iTunes. It parses an .itl and writes only
// UserPlaylist rows into our own store, so it is safe against the hands-off
// Original tree. Because it does write those rows (CreateUserPlaylist, reached
// only when dry_run/dryRun resolves false) it declares CapLibraryWrite next to
// CapLibraryRead; the iTunes files themselves are never written. The push
// direction (PushDirty) is a separate, still-unwired unit and is intentionally
// not exposed here.

type itunesPlaylistImportParams struct {
	// DryRun reports what would be imported without creating rows.
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// LibraryPath is the iTunes library to read: either an `iTunes
	// Library.xml` export or a binary `iTunes Library.itl`. The reader is
	// chosen by extension.
	//
	// Prefer the XML. The binary ITL parser extracts ZERO smart playlists from
	// real 12.13.10.3 libraries while the XML export of the SAME library yields
	// 292, each with an intact Smart Criteria blob (measured 2026-08-10 on the
	// owner's library, and on an April backup, so it is not writeback damage).
	// iTunes maintains both files; this reads the one that is legible.
	//
	// Defaults to config.ITunes.LibraryReadPath, which resolves to the Original
	// XML export unless import_source is "ao". That default was previously
	// refused precisely because it is an XML — now that XML is the better
	// source, it is the sensible default.
	LibraryPath string `json:"libraryPath"`
	// ITLPath is the previous name for LibraryPath, kept so existing callers
	// and saved op params keep working. LibraryPath wins if both are set.
	ITLPath string `json:"itlPath"`
	// OwnerUserID is stamped as CreatedByUserID on every imported playlist.
	//
	// The playlist API scopes list results per user, and CallingUserID returns
	// "_local" only when nobody is authenticated. Importing under "_local"
	// therefore hides every playlist from every logged-in account while the op
	// still reports a healthy count. Set this to the account that should see
	// them.
	OwnerUserID string `json:"ownerUserId"`
	// AllowEmptyQueries permits an apply run to create playlists whose Smart
	// Criteria did not translate to a query. Off by default: importing a
	// silently-empty playlist looks like success and is the exact confusion
	// this op exists to end. The raw criteria blob is stored on every imported
	// row, so shells imported this way can be re-translated once the parser is
	// fixed.
	AllowEmptyQueries bool `json:"allowEmptyQueries"`
}

func (p *Plugin) itunesPlaylistImportDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:      "itunes.playlist-import",
		Preview: sdk.PreviewSpec{Params: itunesPlaylistImportParams{}},
		// Renamed 2026-09-25 (naming audit class 8): every iTunes op lives in itunes.*, whichever Go package implements it.
		FormerIDs:   []string{"maintenance.itunes-playlist-import"},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Import iTunes smart (dynamic) playlists",
		Description: "Reads smart playlists from an iTunes Library.xml export (preferred) or a binary .itl, translates each Smart Criteria blob into our query DSL, and creates a matching smart UserPlaylist. Read-only with respect to iTunes — writes only to our own store. Idempotent: playlists already imported are skipped by iTunes persistent ID. Default dry-run reports what would be imported; set dryRun=false to apply.",
		// ResumeRequeue: playlists already imported are skipped by iTunes persistent ID.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "itunes.playlist-import",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runITunesPlaylistImport,
	}
}

// itunesPlaylistImportKind is the native kind of itunes.playlist-import (F5-10).
const itunesPlaylistImportKind tasks.Kind = "books.itunes.playlist-import"

// playlistImportReader is the reads the import makes.
type playlistImportReader interface {
	// LibraryReadPath is the configured iTunes library path (HEAD:
	// config.AppConfig.ITunes.LibraryReadPath), the default for libraryPath.
	LibraryReadPath() string
	// ProbeSmartPlaylists is a dry run of the migration: it reads the store and
	// writes nothing.
	ProbeSmartPlaylists(lib *itunes.ITLLibrary, ownerUserID string) itunesservice.PlaylistImportResult
	// CountSmartPlaylists is the number of smart playlists in the store.
	CountSmartPlaylists() (int, error)
}

// playlistImportWriter is the write the import makes.
type playlistImportWriter interface {
	// ImportSmartPlaylists creates the UserPlaylist rows the migration found.
	ImportSmartPlaylists(lib *itunes.ITLLibrary, ownerUserID string) itunesservice.PlaylistImportResult
}

// itunesPlaylistImportEnv is what the import's core needs from its engine.
type itunesPlaylistImportEnv struct {
	t6g5Base
	// Global is where HEAD wrote the four attribute lines of this op: the
	// process-wide logger (slog.Default()), not the run's. Native: the run's
	// logger. Keeping HEAD on the global one keeps its output unchanged: the
	// reporter's logger also fans each line out to the op log, the bus and the
	// activity log.
	Global *slog.Logger
}

// runITunesPlaylistImport is the v2 shell: HEAD's decode and dry-run
// resolution, then the shared core.
func (p *Plugin) runITunesPlaylistImport(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params itunesPlaylistImportParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("itunes-playlist-import: bad params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("itunes.playlist-import", params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	return itunesPlaylistImportCore(ctx, params, itunesPlaylistImportEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, !dryRun), Global: slog.Default()})
}

// itunesPlaylistImportKind builds the native kind. Writes found: UserPlaylist
// rows (CreateUserPlaylist, via PlaylistSync); HEAD declares only the
// CapLibraryWrite capability. The dry-run keys are refused, the mode is the
// run's.
func (p *Plugin) itunesPlaylistImportKind(deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	eff := tasks.Writes(tasks.Res("books", string(ops.ResUserState)))
	return tasks.Task(itunesPlaylistImportKind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: t6g5Common(p.itunesPlaylistImportDef(), itunesPlaylistImportKind, eff, sched),
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			var params itunesPlaylistImportParams
			if err := t6g5DecodeParams(itunesPlaylistImportKind, raw, &params, t6g5ModeKeys...); err != nil {
				return struct{}{}, err
			}
			base, err := t6g5NativeBase(itunesPlaylistImportKind, rc, deps, true)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, itunesPlaylistImportCore(rc.Context(), params, itunesPlaylistImportEnv{t6g5Base: base, Global: base.Logger})
		},
	})
}

// itunesPlaylistImportCore is the shared body of both shells. The mode is
// env.Live (an omitted mode is a preview in both engines).
func itunesPlaylistImportCore(ctx context.Context, params itunesPlaylistImportParams, env itunesPlaylistImportEnv) error {
	dryRun := !env.Live
	libPath := strings.TrimSpace(params.LibraryPath)
	if libPath == "" {
		libPath = strings.TrimSpace(params.ITLPath)
	}
	if libPath == "" {
		libPath = strings.TrimSpace(env.Store.LibraryReadPath())
	}
	if libPath == "" {
		return fmt.Errorf("itunes-playlist-import: libraryPath is required " +
			"(itunes.library_read_path is empty)")
	}

	st, err := os.Stat(libPath)
	if err != nil {
		return fmt.Errorf("itunes-playlist-import: cannot read %q: %w", libPath, err)
	}

	// Dispatch on extension. Feeding XML to ParseITL fails in a way that looks
	// like "no playlists found", so the choice must never be implicit.
	isXML := strings.HasSuffix(strings.ToLower(libPath), ".xml")
	source := "itl"
	if isXML {
		source = "xml"
	}
	env.Progress(0, 3, fmt.Sprintf("Phase 1/3: parsing %s source %s (%.1f MB)…",
		source, libPath, float64(st.Size())/(1024*1024)))

	var lib *itunes.ITLLibrary
	if isXML {
		lib, err = itunes.ParseXMLLibraryPlaylists(libPath)
	} else {
		env.Log(slog.LevelWarn, fmt.Sprintf(
			"reading the BINARY .itl at %s — it extracts 0 smart playlists from real "+
				"12.13.10.3 libraries. Point libraryPath at the iTunes Library.xml export instead.", libPath))
		lib, err = itunes.ParseITL(libPath)
	}
	if err != nil {
		return fmt.Errorf("itunes-playlist-import: parse %s %q: %w", source, libPath, err)
	}
	if lib == nil {
		return fmt.Errorf("itunes-playlist-import: parse %s %q returned no library", source, libPath)
	}

	smart := 0
	for _, pl := range lib.Playlists {
		if pl.IsSmart && len(pl.SmartCriteria) > 0 {
			smart++
		}
	}
	env.Progress(1, 3, fmt.Sprintf("Phase 2/3: %d playlists in library, %d smart", len(lib.Playlists), smart))

	// MEASURED 2026-08-10 and unresolved: the binary ITL parser extracts ZERO
	// smart playlists from real iTunes 12.13.10.3 libraries, while the XML
	// export of the SAME library contains 292 "Smart Criteria" blobs (351
	// playlists total). Reproduced on the live library and on an April backup,
	// so it is a parser gap, not writeback data loss. The extraction code does
	// exist (itl_be.go / itl_le.go populate IsSmart + SmartCriteria) — it just
	// does not fire on these files.
	//
	// Without this branch the op's honest output ("0 smart playlists found, 0
	// imported") is indistinguishable from "you have no smart playlists", which
	// is precisely the failure mode this whole op exists to end. Say it loudly.
	if smart == 0 && len(lib.Playlists) > 0 {
		msg := fmt.Sprintf(
			"parsed %d playlists but found 0 with smart criteria — nothing to import. "+
				"This is a KNOWN GAP, not necessarily an empty library: the XML export of the "+
				"same library can contain hundreds of smart playlists the binary ITL parser "+
				"does not surface. Verify with: grep -c 'Smart Criteria' '<library>.xml'",
			len(lib.Playlists))
		env.Global.Warn("itunes-playlist-import: no smart playlists extracted", "source", source, "path", libPath, "playlists", len(lib.Playlists))
		env.Log(slog.LevelWarn, msg)
		env.Progress(3, 3, "0 smart playlists extracted — see log")
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// ALWAYS dry-run first, even when applying. The Smart Criteria format is
	// only partially mapped (ITUNES-SMARTCRIT-PARSE): ParseSmartCriteria now
	// recovers string-operand rules correctly, but the AND/OR flag, the SLst
	// container nesting, numeric/date rules and operator word 0x01000001 are
	// not decoded. TranslateSmartCriteria therefore returns "" for any blob it
	// cannot express exactly — never a partial or match-all query — and this
	// guard refuses to apply while any importable playlist would be created
	// with an empty query. Importing hundreds of empty playlists is worse than
	// importing none: it looks like it worked.
	owner := strings.TrimSpace(params.OwnerUserID)
	probe := env.Store.ProbeSmartPlaylists(lib, owner)
	empties := 0
	for _, it := range probe.Items {
		if it.Status == "would-import" && strings.TrimSpace(it.Query) == "" {
			empties++
		}
	}
	if empties > 0 {
		msg := fmt.Sprintf(
			"%d of %d importable playlists translate to an EMPTY query — their Smart "+
				"Criteria did not survive parsing (ITUNES-SMARTCRIT-PARSE). Importing them "+
				"would create playlists that are silently empty.", empties, probe.Imported)
		env.Log(slog.LevelWarn, msg)
		env.Global.Warn("itunes-playlist-import: empty translated queries",
			"empty", empties, "importable", probe.Imported)

		if !dryRun && !params.AllowEmptyQueries {
			return fmt.Errorf("itunes-playlist-import: refusing to apply — %d of %d "+
				"playlists would be created with an empty query. Fix the Smart Criteria "+
				"parser first, or pass allowEmptyQueries=true to import them as empty "+
				"shells anyway (their raw criteria blob is stored, so they can be "+
				"re-translated later)", empties, probe.Imported)
		}
	}

	res := probe
	if !dryRun {
		res = env.Writer.ImportSmartPlaylists(lib, owner)
	}

	// Report by RE-READING the store, not by trusting the returned counter.
	// On an apply run the authoritative number is how many smart playlists
	// actually exist afterwards.
	verified := -1
	if !dryRun {
		if total, lerr := env.Store.CountSmartPlaylists(); lerr == nil {
			verified = total
		} else {
			env.Global.Warn("itunes-playlist-import: verification re-read failed", "err", lerr)
		}
	}

	mode := "APPLY"
	if dryRun {
		mode = "DRY-RUN"
	}
	env.Global.Info("itunes-playlist-import complete",
		"mode", mode, "source", source, "path", libPath,
		"playlistsInLibrary", len(lib.Playlists),
		"smartFound", res.SmartFound,
		"imported", res.Imported, "skipped", res.Skipped,
		"smartPlaylistsInStoreAfter", verified,
		"owner_user_id", params.OwnerUserID)

	summary := fmt.Sprintf("%s: %d smart playlists found, %d imported, %d skipped",
		mode, res.SmartFound, res.Imported, res.Skipped)
	if verified >= 0 {
		summary += fmt.Sprintf("; %d smart playlists in store after", verified)
	}
	env.Progress(3, 3, summary)

	env.Log(slog.LevelInfo, summary)
	for _, it := range res.Items {
		if it.Status == "unparseable" || it.Status == "create-failed" {
			env.Log(slog.LevelWarn, fmt.Sprintf("%s: %s (%s)", it.Status, it.Title, it.Err))
		}
	}
	return nil
}
