// file: internal/books/integrations_flip.go
// guid: 0ffc1ac8-5416-4442-bd94-fac505f9a848

package books

import (
	"context"
	"errors"
	"fmt"

	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai/openai"
	"github.com/falkcorp/mediacore/integrations/download/deluge"
	"github.com/falkcorp/mediacore/integrations/notify/mail"
	"github.com/falkcorp/mediacore/integrations/notify/webhook"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/module"

	"github.com/falkcorp/audiobook-organizer/internal/books/adapters/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/books/adapters/whisper"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicaps"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m6"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// ABO's integrations flip (F7-09) is ONE decision, integrationsFlipOn, as the
// identity, tasks and backup flips are: the kernel's integrations switch
// (app.Options.IntegrationsBoot), the core adapters ABO enables, the legacy
// routes the integration 404s name, the cutover catalog M6's validation
// Registry is built from, books' Manifest.Requires and Library, and Register's
// adapters and AI capabilities all read it.
//
// Stage 1 of the flip (kernel + books wiring) turns the services on and hands
// books its Deps; HEAD's own AI, metadata, Deluge and notify paths keep running
// alongside until the later stages move their callers onto Deps (search and
// library: stage 3; AI, notify and plugins: stage 4). The books.whisper_local
// adapter waits for its Runner over HEAD's uv launcher (stage 4), and books'
// derived indexes for the search switch (stage 3). Stage 2 adds the cutover:
// books.level-4 and M6 in the manifest's list (flipShapeOptions, cutover.go)
// and the credentials repair in the cutover catalog.

// integrationsFlipOn reports whether this build runs ABO's integrations on
// core: always, from the F7-09 flip.
func integrationsFlipOn() bool { return true }

// declareIntegrations sets the integrations switch on ao and everything core
// needs with it. serve and the offline commands both call it, so an offline
// open of a flipped store claims the integrations and index keyspaces the
// flip wrote instead of refusing them as foreign. olStore is books'
// books.openlibrary dump store (nil offline: the adapters are judged, never
// run, there).
func declareIntegrations(ao *app.Options, olStore func() *openlibrary.OLStore, excludePaths ...string) error {
	ao.IntegrationsBoot = true
	core, err := coreAdapters()
	if err != nil {
		return err
	}
	ao.Adapters = core
	ao.OperatorInstances = operatorInstances()
	ao.IntegrationLegacyRoutes = integrationLegacyRoutes()
	for _, p := range excludePaths {
		if p != "" {
			ao.LibraryExcludePaths = append(ao.LibraryExcludePaths, p)
		}
	}
	// The scanner's exclusion marker, so core's library browse route marks an
	// excluded folder and the picker can offer to include it again (R33).
	ao.LibraryExclusionMarkers = []string{roots.ExclusionMarker}
	own, err := booksAdapters(olStore)
	if err != nil {
		return err
	}
	ao.CutoverCatalogs = []app.CutoverCatalog{{
		Module: string(ID), Adapters: own, AICapabilities: aicaps.Specs(), Topics: topics.Specs(),
		Repair: repairMetadataCredentials,
	}}
	return nil
}

// repairMetadataCredentials is books' cutover repair (brief obligation 4):
// m6.RepairMetadataCredentials over core's instance store, run at the end of
// P4b on every boot, after M6 and before the Registry is built. A store an M6
// without the credentials fold already wrote (a prod-copy rehearsal, or a build
// that took that M6 through its cutover) has dotted credentials.<k> settings the
// create-only importer cannot correct, and its metadata sources would load
// integration_settings_invalid; on every other store it finds nothing (the
// repair is idempotent and touches only migration-origin metadata rows), so
// running it each boot is cheap and safe. The counts are logged, never a value.
func repairMetadataCredentials(ctx context.Context, in app.CutoverRepair) error {
	res, err := m6.RepairMetadataCredentials(ctx, m6.RepairConfig{
		Store: in.Instances, Secrets: in.Secrets, NewBatch: in.NewBatch,
		SecretValue: in.SecretValue, Audit: in.Audit, By: flipshape.IntegrationsCutoverID,
	})
	if err != nil {
		return err
	}
	if res.Repaired > 0 {
		logger.FromContext(ctx).With("subsystem", "books-cutover").Info("books: repaired the credentials of migrated metadata sources",
			"repaired", res.Repaired, "unchanged", res.Unchanged, "skipped", res.Skipped)
	}
	return nil
}

// coreAdapters are the core adapters ABO enables: Deluge, email, webhook and
// OpenAI-compatible endpoints (05-metadata M1.10). A descriptor that cannot be
// built fails Options, never dropped.
func coreAdapters() ([]integrations.Descriptor, error) {
	var out []integrations.Descriptor
	var errs []error
	for _, a := range []struct {
		name string
		f    func() (integrations.Descriptor, error)
	}{{"deluge", deluge.Descriptor}, {"email", mail.Descriptor}, {"webhook", webhook.Descriptor}, {"openai_compat", openai.Descriptor}} {
		d, err := a.f()
		if err != nil {
			errs = append(errs, fmt.Errorf("books: core adapter %s: %w", a.name, err))
			continue
		}
		out = append(out, d)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// operatorInstances is ABO's M1.10 table (05-metadata M1.10, M1.4 step 2):
// the five instances an operator value may create with no stored row, with
// the adapter each runs. An operator layer that names one of them, such as
// an env-only ABO_INTEGRATIONS_DOWNLOAD_DELUGE_URL on a store M6 wrote no
// Deluge row for, yields the effective instance with this stable ID and
// Stored=false, as HEAD's env-only Deluge, OpenAI, metadata keys and SMTP
// settings were effective with nothing stored. Any other unstored instance an
// operator names reports "adapter not in this binary". The other ai/<row id>
// rows are not here: HEAD had no operator key for them, so each has a row.
func operatorInstances() map[integrations.Ref]integrations.AdapterID {
	return map[integrations.Ref]integrations.AdapterID{
		{Kind: integrations.KindDownload, Instance: "deluge"}:       deluge.AdapterID,
		{Kind: integrations.KindAI, Instance: "openai"}:             openai.AdapterID,
		{Kind: integrations.KindMetadata, Instance: "google-books"}: metadata.GoogleBooks,
		{Kind: integrations.KindMetadata, Instance: "hardcover"}:    metadata.Hardcover,
		{Kind: integrations.KindNotify, Instance: "email"}:          mail.AdapterID,
	}
}

// booksAdapters are books' own adapters (Registrar.Adapter): the six metadata
// sources, the whisper server, and the local whisper process over HEAD's uv
// launcher (transcribe.LocalRunner), which M6 writes for a HEAD local_process
// endpoint. olStore may be nil.
func booksAdapters(olStore func() *openlibrary.OLStore) ([]integrations.Descriptor, error) {
	ds, err := metadata.Descriptors(metadata.Options{OLStore: olStore})
	if err != nil {
		return nil, fmt.Errorf("books: metadata adapters: %w", err)
	}
	ws, err := whisper.ServerDescriptor()
	if err != nil {
		return nil, fmt.Errorf("books: whisper adapter: %w", err)
	}
	wl, err := whisper.LocalDescriptor(transcribe.LocalRunner{})
	if err != nil {
		return nil, fmt.Errorf("books: whisper local adapter: %w", err)
	}
	return append(ds, ws, wl), nil
}

// integrationLegacyRoutes are ABO's routes that still answer a probe core's
// integration routes do not answer for the kind yet: the AI connection test
// and Deluge's status and connection test (ruling R5). Stage 4 moves the SPA
// onto the integration routes and retires them.
func integrationLegacyRoutes() app.IntegrationLegacyRoutes {
	const until = "the SPA moves to /api/core/v1/integrations (F7-09 stage 4)"
	return app.IntegrationLegacyRoutes{
		integrations.KindAI: {Test: app.IntegrationLegacyRoute{Route: "POST /api/v1/ai/test-connection", Until: until}},
		integrations.KindDownload: {
			Health: app.IntegrationLegacyRoute{Route: "GET /api/v1/deluge/status", Until: until},
			Test:   app.IntegrationLegacyRoute{Route: "POST /api/v1/deluge/test-connection", Until: until},
		},
	}
}

// booksRequires is Manifest.Requires: every kind books uses, none required.
// HEAD runs with no metadata source, Deluge, AI endpoint or notification
// channel configured, so a missing one never fails the boot.
func booksRequires() []module.CapabilityRequirement {
	return []module.CapabilityRequirement{
		{Kind: integrations.KindMetadata, Why: "Metadata sources fill in titles, authors, series and covers for imported books."},
		{Kind: integrations.KindDownload, Why: "A download client lets books import finished downloads and follow files it moves."},
		{Kind: integrations.KindAI, Why: "AI endpoints power metadata parsing, deduplication review and transcription."},
		{Kind: integrations.KindNotify, Why: "Notification channels deliver book events to e-mail or webhooks."},
	}
}

// booksLibraryRoles is Manifest.Library: the organized library is required
// (books' root_dir), import folders are optional.
func booksLibraryRoles() []library.RoleRequirement {
	return []library.RoleRequirement{
		{Role: library.RoleLibrary, Required: true, Why: "Books organizes audiobooks into the library root."},
		{Role: library.RoleImport, Why: "Import folders are scanned for new audiobooks to add."},
	}
}

// registerIntegrations is Register's integrations part: books' adapters and
// its 13 AI capabilities, whose handles it binds on Deps.AI (ai_flip.go).
func (m *booksModule) registerIntegrations(r *module.Registrar) error {
	ds, err := booksAdapters(m.liveOLStore)
	if err != nil {
		return err
	}
	for _, d := range ds {
		r.Adapter(d)
	}
	for _, s := range aicaps.Specs() {
		r.AICapability(s)
	}
	return m.bindAI(r)
}

// liveOLStore is the books.openlibrary adapter's dump store: the server's,
// once it is built.
func (m *booksModule) liveOLStore() *openlibrary.OLStore {
	if srv := m.srv.Load(); srv != nil {
		return srv.LiveOLStore()
	}
	return nil
}
