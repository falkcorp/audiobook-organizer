// file: internal/books/retired_operator_settings.go
// version: 1.0.0
// guid: 8d3a6e15-2f94-4b7c-9c08-4e1b7a5d0f63
// last-edited: 2026-11-28

package books

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// RefuseRetiredOperatorSettings refuses a boot while the host still sets an
// operator-layer setting the flip stopped reading (cutover.RefusedOperatorPaths):
// the old openai path integrations.ai.openai.base_url and any
// integrations.metadata.<source id>.credentials.<k>, by their canonical env name
// or as a key of the operator file.
//
// Core cannot do this. RetiredName names one env name or one flat top-level file
// key, so it cannot hold a nested file path or a family of env names, and a path
// the app does not declare as passthrough is dropped by core with a warning at
// most (a file key) or a "duplicate path or env name" error that says nothing
// about what to do (a family env name with a hyphenated id or key). The setting
// would stop applying without a word, and an openai request would go, with its
// API key, to a different host than the host file says. So the same raw look as
// refuseHEADKeyedConfigFile: the environment and the --config file are read here,
// before core, and the boot is refused by key name.
//
// The refusal never copies or rewrites a value and never prints one: it names the
// env variable or the file and the path, and what to set instead. The deploy
// pre-flight (scripts/deploy_env_check.py) refuses the same env names before
// install; it reads no host, so a key of the operator file is caught only here.
func RefuseRetiredOperatorSettings(configFile string, environ []string) error {
	type use struct{ what, why string }
	var uses []use
	rules := cutover.RefusedOperatorPaths()
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || value == "" {
			continue // unset, as core reads it (05-config section 1.3.5)
		}
		for _, r := range rules {
			direct, viaFile := r.EnvForms(name)
			if !direct && !viaFile {
				continue
			}
			// A literal null is unset for the variable itself. For <NAME>_FILE
			// the value is a file path, and the literal is tested against the
			// file's contents, so a path "null" is a file core tries to read: that
			// is refused, never skipped. (Python's check names variables and reads
			// no value, so it errs toward refusing the same.)
			if value == "null" && !viaFile {
				continue
			}
			uses = append(uses, use{"the environment variable " + name + " (" + r.Path + ")", r.EnvMessage()})
		}
	}
	for _, p := range operatorFileSettings(configFile) {
		for _, r := range rules {
			if r.MatchesPath(p) {
				uses = append(uses, use{"the operator file " + configFile + " sets " + p, r.Message})
			}
		}
	}
	if len(uses) == 0 {
		return nil
	}
	slices.SortFunc(uses, func(a, b use) int { return strings.Compare(a.what, b.what) })
	parts := make([]string, 0, len(uses))
	for _, u := range uses {
		parts = append(parts, u.what+": "+u.why)
	}
	return fmt.Errorf("books: the host sets operator settings the flipped service no longer reads, so it stops rather than run on a different setting than the host says (%w): %s",
		coreconfig.ErrRetiredName, strings.Join(parts, "; "))
}

// RefuseOperatorLayers is the refusals the boot makes over the operator layers
// that read them raw, in one place: ResolveBootPaths and OperatorAppConfig call it for the boot and
// config check calls it for the same answer, so the three cannot drift. It runs
// the three checks that read the layers raw, before core:
//
//   - refuseHEADHomeFile: the HEAD settings file at the home directory, which
//     HEAD read by default and nothing reads now (only when no --config is given);
//   - refuseHEADKeyedConfigFile: HEAD's flat keys in the --config file;
//   - RefuseRetiredOperatorSettings: the retired operator settings, by
//     environment name, by <NAME>_FILE or by key of the operator file.
//
// Every one that applies is reported, joined, and none prints a value. When
// exactly one applies its error is returned as it is, so the boot's text for a
// single refusal is what it was before the three were joined. nil when the boot
// would refuse none of them.
//
// What it does not hold, and so what config check does not learn from it:
//
//   - by design, because config check does no storage resolution and never runs a
//     module's Register: refuseOrphanedStore needs the resolved store path, and
//     refuseOwnerRequiredOff reads core's loaded config;
//   - what is not a refusal: ProjectOperatorSettings, the projection that fails on
//     a value it cannot read. config check runs it separately, after this and
//     after core's own check, when neither stopped;
//   - what needs the store or the host, which config check cannot judge at all:
//     errABSFlagDrift (the stored ABS setting against the operator's), an unusable
//     state directory (found when core opens it), initEncryption (the key file
//     in it), guardAgainstKeyRegeneration (the key file against the store) and
//     refuseUnmarkedStore (the opened store's spec, Register's check);
//   - what Register judges over the effective settings, stored values included,
//     which config check has only the operator layers of: errABSMisconfigured
//     (server.ValidateABSConfig: the ABS API enabled with a missing or too-short
//     JWT secret) and bootSettings' config.NormalizeAndValidate ("invalid
//     configuration"; the CLI's initConfig only warns on it). For the second,
//     config check runs config.Problems over the operator projection and refuses
//     the problems of the settings an operator layer sets (OperatorProblems), so
//     a bad operator value no longer passes; a problem that needs a stored value
//     (a stored disk-quota switch beside an operator percentage, stored protected
//     paths beside an operator iTunes path) or sits on a setting only the store
//     holds is judged at start alone, which is why a passing check says so;
//   - the rest of Register's returns, which judge no operator layer by itself:
//     the cutover list that could not be built (m.cutoverErr: the manifest, not a
//     setting), the store tunables and the Access allow-list reads
//     (storeTunablesFrom, cfaccessAllowedEmails: effective values core has
//     already typed), the
//     store's open and its HNSW clean-stop marker, the settings projection's
//     start over the store (installAppConfig), the identity wiring (identityFor,
//     but for refuseOwnerRequiredOff above), the built server's own refusals
//     (newServer, the legacy manifest and routes, identityTies) and the account
//     lifecycle. Those are not enumerated one by one.
//
// TestRefuseOperatorLayers_IsTheOnlyCallerOfEveryOperatorLayerRefusal derives the
// list of refuse* functions from this package's source, so one added to the boot
// path under that naming without being added here fails a test instead of leaving
// config check green. It does not see a refusal written under another name.
func RefuseOperatorLayers(configFile string, environ []string) error {
	var errs []error
	for _, err := range []error{
		refuseHEADHomeFile(configFile),
		refuseHEADKeyedConfigFile(configFile),
		RefuseRetiredOperatorSettings(configFile, environ),
	} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

// operatorFileSettings lists the dotted paths of every set leaf under the
// operator file's integrations key. A leaf that is null supplies nothing (a YAML
// null is unset, 05-config section 1.3.5). A file that does not exist or does not
// parse as a mapping lists none: core judges the file itself.
func operatorFileSettings(configFile string) []string {
	if configFile == "" {
		return nil
	}
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return nil
	}
	var top map[string]any
	if yaml.Unmarshal(raw, &top) != nil {
		return nil
	}
	var out []string
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch t := v.(type) {
		case nil:
		case map[string]any:
			for k, c := range t {
				walk(prefix+"."+k, c)
			}
		default:
			out = append(out, prefix)
		}
	}
	walk("integrations", top["integrations"])
	slices.Sort(out)
	return out
}
