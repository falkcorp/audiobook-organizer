// file: internal/plugins/dedup/plugin.go
// version: 1.26.2
// guid: d1e2f3a4-b5c6-7890-abcd-ef1234567890
// last-edited: 2026-12-06

// Package dedup is the UOS plugin for deduplication operations.
// It wraps the internal dedup.Engine and registers OperationDefs through
// the public pkg/plugin/sdk interface.
package dedup

import (
	"context"
	"encoding/json"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// Plugin is the dedup plugin. It wraps the shared dedup.Engine and embedding store so that
// the Run functions can call engine methods without importing internal packages.
type Plugin struct {
	engine         *dedupengine.Engine
	store          pluginStore
	embeddingStore *database.EmbeddingStore
	registry       sdk.Registry                        // set in Register; used by ops that enqueue follow-on work
	toolRegistry   interface{ Available(string) bool } // optional; guards ops that require external binaries
	// rescoreStart starts the live re-band a dedup.signals save queues
	// (SetRescoreStarter).
	rescoreStart func(ctx context.Context, params json.RawMessage) (string, error)

	// opStatus lets dedup.run-all follow the child ops it enqueues. Wired in
	// register.go from the plugin store; nil makes that op fail with a clear
	// error rather than run blind.
	opStatus opStatusReader
	// runAllPollInterval, rescorePreviewFn and operationsPausedFn are test seams for dedup.run-all;
	// zero/nil mean the production poll cadence, Engine.Rescore(apply=false)
	// and registry.OperationsPaused.
	runAllPollInterval time.Duration
	rescorePreviewFn   func(context.Context) (dedupengine.RescoreResult, error)
	operationsPausedFn func() bool
}

// SetRescoreStarter wires how a dedup.signals save starts its live re-band
// (dedupScoreSink): the server starts books.dedup.rescore on core with params
// and returns the run id. Nil: the save reports the manual re-band remedy.
func (p *Plugin) SetRescoreStarter(start func(ctx context.Context, params json.RawMessage) (string, error)) {
	p.rescoreStart = start
}

// SetToolRegistry wires the tool registry for Ollama availability checks.
// Call before Register so that guarded ops (e.g. reembed-embeddings) can
// fail fast when the required binary is absent.
func (p *Plugin) SetToolRegistry(r interface{ Available(string) bool }) {
	p.toolRegistry = r
}

// New constructs a dedup Plugin. engine and embeddingStore may be nil if embedding is disabled;
// the embed-scan op will return a descriptive error when run.
func New(engine *dedupengine.Engine, store pluginStore, embeddingStore *database.EmbeddingStore) *Plugin {
	return &Plugin{engine: engine, store: store, embeddingStore: embeddingStore}
}

// pluginStore is what this plugin reads and writes, measured with an
// empty-interface compiler probe under -gcflags=-e: ten methods plus one
// forwarding constraint, embedded by name. It was pluginStore -- 398
// methods -- until 2026-08-19. It embedded database.SettingsStore for
// config.NewUpdateService until F3-07 deleted that (settings are written
// through the config Facade); the two settings rows below are the done flags
// the maintenance kinds keep (emb_reencode, kinds_scoring, purge_legacy_fp).
type pluginStore interface {
	GetSetting(key string) (*database.Setting, error)
	SetSetting(key, value, typ string, isSecret bool) error
	// dedupengine.DetectSplitBookCandidates.
	dedupengine.Store

	pluginBookReader
	pluginBookWriter
}

// pluginBookReader is the plugin's book, file and author reads.
type pluginBookReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	GetAllAuthors() ([]database.Author, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

// pluginBookWriter is the plugin's book writes. quarantine-chapter-artifacts
// soft-deletes under the per-book lock (ModifyBook).
type pluginBookWriter interface {
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}
