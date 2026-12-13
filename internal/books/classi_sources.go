// file: internal/books/classi_sources.go
// guid: 2e8f4b17-9d3c-4a61-b0e5-7c1f3a9d6e28

package books

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	metadataadapters "github.com/falkcorp/audiobook-organizer/internal/books/adapters/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	cphttp "github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// The class-i inputs left config.Config at the F7-09 flip (the 16 rows of
// cutover.Table with ClassInput). Each one's reader is installed here, over its
// native store, once Register has the library scope and the integrations
// Registry:
//
//   - root_dir: core.library.roots' books-library entry (roots.Reader.RootDir)
//   - protected_paths: core.library.protected_paths
//   - deluge_path_mappings, itunes.path_mappings: core.library.mappings,
//     Sources "download:deluge" and "itunes", their Local resolved to a host path
//   - deluge_web_url, download_client.*: the download/deluge instance's url
//   - openai_base_url: the ai/openai instance's url
//   - ai_endpoints: the ai/<id> instances (the inverse of M6's mapping)
//   - metadata_sources: the metadata/<id> instances, each credential read from
//     the secret M6 bound under the instance's declared field (google-books
//     api_key as Credentials["apiKey"], hardcover api_token as
//     Credentials["api_token"]); with no metadata instance at all, HEAD's
//     defaults (an unset metadata_sources kept them)
//   - path_aliases is read by the SPA only, and plugins.* by nothing.
//
// TODO(F7-09 stage 4): the AI, Deluge and metadata readers go with the HEAD
// clients that call them (aicall, Deps.Downloads, the books metadata chain).

const keyProtectedPaths coreconfig.Path = "core.library.protected_paths"

// classISources is what installClassISources needs from Deps.
type classISources struct {
	scope  library.Scope
	legacy storage.LegacyRange
	config interface {
		Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
	}
	registry *integrations.Registry
	// rootsConfig is where books' import roots are written (core.library.roots,
	// ruling R19); nil with no core config, which installs a read-only
	// service whose adds and removes fail.
	rootsConfig roots.ConfigStore
	// gate is core's provider gate (Deps.HTTP): the metadata instances' holds
	// and daily quotas. nil: none to read.
	gate *cphttp.Registry
	// secret is a secret's value by name, "" when unset or unreadable; nil
	// with no core config.
	secret func(name string) string
}

// installClassISources installs every reader and returns the func that puts
// the previous ones back. A nil scope (no library: a boot without the
// integrations switch) installs only what the other handles allow.
func installClassISources(src classISources) (restore func(), reader *roots.Reader) {
	var undo []func()
	if src.scope != nil {
		scans := roots.NewScanStore(src.legacy)
		reader = roots.NewReader(src.scope, scans)
		undo = append(undo, libroot.Install(reader.RootDir))
		// HEAD's import paths are books' import roots (R19): the readers read
		// them, the scanner records a scan in the rootscan row, and the
		// import-paths routes add and remove core.library.roots entries.
		var w *roots.Writer
		if src.rootsConfig != nil {
			w = roots.NewWriter(src.rootsConfig)
		}
		undo = append(undo, roots.Install(roots.NewService(reader, scans, w, src.scope)))
		undo = append(undo, libroot.InstallMappings(scopeMappings(src.scope)))
	}
	if src.config != nil {
		acc := src.config
		undo = append(undo, libroot.InstallProtectedPaths(func() []string { return protectedPaths(acc) }))
	}
	if reg := src.registry; reg != nil {
		undo = append(undo, deluge.InstallWebURL(func() string { return instanceURL(reg, integrations.KindDownload, "deluge") }))
		undo = append(undo, config.InstallOpenAIBaseURL(func() string { return instanceURL(reg, integrations.KindAI, "openai") }))
		undo = append(undo, metadata.InstallSources(func() []config.MetadataSource { return metadataSourcesOf(reg, src.secret) }))
		// metafetch's source walk leases the metadata instances (stage 4b).
		undo = append(undo, metadata.InstallProviders(metadataadapters.NewProviders(reg, src.gate)))
	}
	return func() {
		for _, u := range slices.Backward(undo) {
			u()
		}
	}, reader
}

// protectedPaths is core.library.protected_paths, nil when unset or unreadable.
func protectedPaths(acc interface {
	Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
}) []string {
	st, ok := acc.Lookup(keyProtectedPaths)
	if !ok || len(st.Effective) == 0 {
		return nil
	}
	var out []string
	if json.Unmarshal(st.Effective, &out) != nil {
		return nil
	}
	return out
}

// scopeMappings reads core.library.mappings through the scope's mapper, each
// Local resolved to the host path it names. A mapping whose root is not
// registered (or not readable by books) is left out, as the mapper leaves it
// out of ToLocal.
func scopeMappings(sc library.Scope) func(source string) []libroot.PathMap {
	return func(source string) []libroot.PathMap {
		var out []libroot.PathMap
		for _, m := range sc.Mapper().Mappings(source) {
			abs, err := sc.Abs(m.Local)
			if err != nil {
				continue
			}
			out = append(out, libroot.PathMap{From: m.Remote, To: abs})
		}
		return out
	}
}

// instanceURL is an enabled instance's url setting, "" when there is none.
func instanceURL(reg *integrations.Registry, kind integrations.Kind, id integrations.InstanceID) string {
	inst, ok := reg.Config(integrations.Ref{Kind: kind, Instance: id})
	if !ok || !inst.Enabled {
		return ""
	}
	return stringSetting(inst.Settings, "url")
}

func stringSetting(s map[string]any, k string) string {
	v, _ := s[k].(string)
	return v
}

// metadataCredentials maps a metadata instance's declared secret field to the
// Credentials key HEAD's client reads (m6/credentials.go binds every source's
// credential under the declared field).
var metadataCredentials = map[string]struct{ field, key string }{
	"google-books": {field: "api_key", key: "apiKey"},
	"hardcover":    {field: "api_token", key: "api_token"},
}

// metadataSourcesOf is HEAD's metadata_sources list over the metadata
// instances, in priority order, each with the credential its secret holds.
// A Registry with no metadata instance at all gives HEAD's defaults, as an
// unset metadata_sources did; an instance list the operator emptied is
// impossible to tell from that, and HEAD's behaviour was the same.
func metadataSourcesOf(reg *integrations.Registry, secret func(string) string) []config.MetadataSource {
	var out []config.MetadataSource
	for inst := range reg.Instances(integrations.KindMetadata) {
		ms := config.MetadataSource{
			ID: string(inst.Ref.Instance), Name: inst.Name, Enabled: inst.Enabled, Priority: inst.Priority,
			BaseURL: stringSetting(inst.Settings, "base_url"),
		}
		if inst.Limits != nil {
			ms.RateLimit.MaxConcurrent = inst.Limits.MaxConcurrent
		}
		if c, ok := metadataCredentials[ms.ID]; ok {
			ms.RequiresAuth = true
			if secret != nil {
				if v := secret("integrations.metadata." + ms.ID + "." + c.field); v != "" {
					ms.Credentials = map[string]string{c.key: v}
				}
			}
		}
		out = append(out, ms)
	}
	if out == nil {
		return config.DefaultMetadataSources()
	}
	slices.SortStableFunc(out, func(a, b config.MetadataSource) int {
		if a.Priority != b.Priority {
			return a.Priority - b.Priority
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// configLookup is acc as the Lookup the readers need, nil when there is no
// core config boot (a nil interface, not a typed nil).
func configLookup(acc interface {
	Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
}) interface {
	Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
} {
	if acc == nil {
		return nil
	}
	return acc
}

// secretReader is acc's Secret as a by-name read, nil when there is no core
// config boot.
func secretReader(acc interface {
	Secret(ctx context.Context, name secrets.Name) (secrets.Value, secrets.Meta, error)
}) func(string) string {
	if acc == nil {
		return nil
	}
	return func(name string) string {
		v, _, err := acc.Secret(context.Background(), secrets.Name(name))
		if err != nil {
			return ""
		}
		return v.Reveal()
	}
}

// rootsConfigOf is acc as the roots writer's store, nil (not a typed nil) when
// there is no core config.
func rootsConfigOf(acc roots.ConfigStore) roots.ConfigStore {
	if acc == nil {
		return nil
	}
	return acc
}
