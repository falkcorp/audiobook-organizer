// file: cmd/offline.go
// version: 1.1.0
// guid: deab4331-88da-46d1-b820-c48adf25a336
// last-edited: 2026-11-19

package cmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	"github.com/falkcorp/mediacore/app"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/module"
)

// offlineOptions is the app.Options core's offline commands run with,
// resolved when one runs, after its flags are parsed and the config loaded.
// A var so a test can point it at a temporary store.
var offlineOptions = func() (app.Options, error) {
	boot, err := rootBootInputs()
	if err != nil {
		return app.Options{}, err
	}
	return books.OfflineOptions(boot)
}

// configCheckName is core's offline config check (app.OfflineCommands).
const configCheckName = "config check"

// configCheckOptions is the app.Options config check runs with: the root
// flags' layers and ABO's identity, with no config load and no store or
// state-directory resolution (both would refuse a boot-refusing retired
// name before the check could report it). A var so a test can see it used.
var configCheckOptions = func() (app.Options, error) {
	boot, err := rootBootInputs()
	if err != nil {
		return app.Options{}, err
	}
	return books.ConfigCheckOptions(boot), nil
}

// configCheckRefusal is what the books boot refuses over the operator layers
// that core's retired list cannot hold: the old openai path and the metadata
// credentials family (by environment variable, by <NAME>_FILE or by key of the
// --config file), HEAD's flat keys in the --config file, and the HEAD home
// settings file. It is books.RefuseOperatorLayers, the one function the boot
// calls too, so config check is not green on a setting the boot refuses. A var
// so a test can see it used.
var configCheckRefusal = func() error {
	boot, err := rootBootInputs()
	if err != nil {
		return err
	}
	return books.RefuseOperatorLayers(boot.ConfigFile, os.Environ())
}

// configCheckProjection is the projection of the operator layers the boot's
// initConfig runs after its refusals (books.ProjectOperatorSettings), run by
// config check once no refusal stopped the load. own is the command's own
// arguments: core's check decodes the --set flags in them, so the projection
// reads the same ones (configCheckSetFlags). A var so a test can see it used.
var configCheckProjection = func(own []string) error {
	boot, err := rootBootInputs()
	if err != nil {
		return err
	}
	set, err := configCheckSetFlags(own)
	if err != nil {
		return err
	}
	if len(set) > 0 {
		// As core's check does (core/app/offline_config.go): --set flags replace
		// the root flags as the flag layer, so the projection reads the layer the
		// check decoded.
		boot.Flags = set
	}
	cfg, locks, err := books.ProjectOperatorSettingsLocked(context.Background(), books.Module(), boot)
	if err != nil {
		return err
	}
	// What the boot refuses as "invalid configuration" (config.NormalizeAndValidate,
	// bootSettings), for the settings an operator layer sets. The projection above
	// accepts such a value (it decodes), so without this a check passed what start
	// refuses. A setting only the store holds is not judged here.
	if probs := books.OperatorProblems(cfg, locks); len(probs) > 0 {
		return invalidOperatorSettings(probs)
	}
	return nil
}

// invalidOperatorSettings is the refusal configCheckProjection returns for the
// problems of operator-set settings: one line per problem, each leading with the
// setting's name. It is printed beside core's report, as a projection error is.
type invalidOperatorSettings []string

func (e invalidOperatorSettings) Error() string {
	return "invalid configuration: " + strings.Join(e, "\ninvalid configuration: ")
}

// configCheckPassed is the one line a passing config check ends with: what it
// judged and what it did not.
const configCheckPassed = "checked: operator-supplied values; stored values are validated at start"

// configCheckSetFlags is the --set <path>=<value> flags of config check's own
// arguments, parsed by the grammar core's check parses them with (the standard
// flag package: --set p=v, --set=p=v, -set p=v). Core has already refused a
// malformed or repeated one by the time the projection runs, so an error here is
// a flag core accepts and this does not; it is returned, not dropped.
func configCheckSetFlags(own []string) (map[coreconfig.Path]string, error) {
	set := map[coreconfig.Path]string{}
	if err := configCheckFlagSet(set).Parse(own); err != nil {
		return nil, fmt.Errorf("%s: reading --set for the projection: %w", configCheckName, err)
	}
	return set, nil
}

// configCheckFlagSet is config check's own flag set as core's check defines it
// (core/app/offline_config.go: --set and nothing else), over the standard flag
// package so the grammar is the same one, collecting each --set into set.
func configCheckFlagSet(set map[coreconfig.Path]string) *flag.FlagSet {
	fl := flag.NewFlagSet(configCheckName, flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	fl.Func("set", "", func(v string) error {
		p, val, ok := strings.Cut(v, "=")
		if !ok || p == "" {
			return fmt.Errorf("--set wants <path>=<value>")
		}
		set[coreconfig.Path(p)] = val
		return nil
	})
	return fl
}

// errConfigCheckProjection is config check's own refusal for configCheckProjection:
// the error printed above it names the setting, never its value.
var errConfigCheckProjection = errors.New("config check: an operator setting cannot be read as the service reads it, so it would stop at boot")

// errConfigCheckInvalid is config check's own refusal for the problems of
// operator-set settings (invalidOperatorSettings), printed above it.
var errConfigCheckInvalid = errors.New("config check: an operator setting is one the service refuses to start with (invalid configuration), so it would stop at boot")

// errConfigCheckOperatorRefusal is config check's own refusal for configCheckRefusal,
// beside core's count of retired names: what the boot refuses (a retired setting,
// HEAD's flat keys in the --config file, or HEAD's old home settings file) is
// printed above it, by name and never a value, and the line fits each of them.
var errConfigCheckOperatorRefusal = errors.New("config check: the host's operator settings or settings files are ones the service refuses to start with, so it would stop at boot")

// addOfflineCommands wraps each entry of app.OfflineCommands as a cobra
// command under root (06 §6.4.5; MOD2-4, R9-9, COR9-6): core's offline
// commands are reachable from ABO's CLI without ABO importing kernel. An
// entry's space-separated Name is its path; a parent ("storage") is made
// once and holds no Run of its own. Cobra parses none of the command's
// flags, so Run parses its own and its help is core's; the root's
// persistent flags (--db, --config, --db-type and the rest) are taken out
// of the arguments and parsed first, then the config is loaded with them
// (the root's PersistentPreRun skips these commands, which would load it
// before the flags were set), so an offline command names the same store
// serve would. The list is read twice: here, for the names and the help,
// with ABO's identity only; and when a command runs, with the store path
// and state directory config resolves, and the module built over them
// (books.OfflineModule), so the plan carries the same steps serve's does.
func addOfflineCommands(root *cobra.Command, mods func(app.Options) []module.Module) {
	parents := map[string]*cobra.Command{}
	for _, c := range app.OfflineCommands(app.Options{AppID: books.AppID}, mods(app.Options{AppID: books.AppID})...) {
		path := strings.Fields(c.Name)
		if len(path) == 0 {
			continue
		}
		parent := root
		for i, p := range path[:len(path)-1] {
			key := strings.Join(path[:i+1], " ")
			next, ok := parents[key]
			if !ok {
				next = &cobra.Command{Use: p, Short: "Offline " + key + " commands"}
				parent.AddCommand(next)
				parents[key] = next
			}
			parent = next
		}
		name := c.Name
		parent.AddCommand(&cobra.Command{
			Use:                path[len(path)-1],
			Short:              c.Short,
			Long:               c.Long,
			DisableFlagParsing: true,
			SilenceUsage:       true,
			Annotations:        map[string]string{skipAppInitAnnotation: "true"},
			RunE: func(cmd *cobra.Command, args []string) error {
				persistent := cmd.Root().PersistentFlags()
				own, inherited := splitFlags(persistent, args)
				if err := persistent.Parse(inherited); err != nil {
					return err
				}
				// Help needs no store: it is printed before config would
				// resolve (and perhaps create) the state directory.
				opts := app.Options{AppID: books.AppID}
				var operatorRefusal error
				if !wantsHelp(own) {
					var err error
					if name == configCheckName {
						// config check reports the retired names a boot would
						// refuse, so it must not run the config load that refuses
						// them, and it opens nothing: the operator layers alone.
						// The books boot refuses a few more (configCheckRefusal);
						// they are reported beside core's list, not instead of it.
						opts, err = configCheckOptions()
						if err == nil {
							operatorRefusal = configCheckRefusal()
						}
					} else if err = initConfig(); err == nil {
						opts, err = offlineOptions()
					}
					if err != nil {
						return err
					}
				}
				for _, oc := range app.OfflineCommands(opts, mods(opts)...) {
					if oc.Name == name {
						runErr := oc.Run(cmd.Context(), own, cmd.OutOrStdout())
						if name == configCheckName && operatorRefusal == nil && runErr == nil && !wantsHelp(own) {
							// Nothing refused and core found nothing: run the
							// projection the boot runs after both, so a value it
							// cannot read is reported here, not first by serve.
							if perr := configCheckProjection(own); perr != nil {
								// Printed once, here, beside core's report; the error
								// returned is the count line alone, as for a refusal.
								runErr = errConfigCheckProjection
								var invalid invalidOperatorSettings
								if errors.As(perr, &invalid) {
									runErr = errConfigCheckInvalid
								}
								if _, werr := fmt.Fprintln(cmd.OutOrStdout(), perr); werr != nil {
									runErr = errors.Join(runErr, werr)
								}
							} else if _, werr := fmt.Fprintln(cmd.OutOrStdout(), configCheckPassed); werr != nil {
								runErr = werr
							}
						}
						if operatorRefusal != nil {
							if _, werr := fmt.Fprintln(cmd.OutOrStdout(), operatorRefusal); werr != nil {
								runErr = errors.Join(runErr, werr)
							}
							runErr = errors.Join(runErr, errConfigCheckOperatorRefusal)
						}
						return runErr
					}
				}
				return fmt.Errorf("%s: not an offline command of this build", name)
			},
		})
	}
}

// splitFlags separates args into the flags fs defines, each with its value
// (--name=v, --name v, -n v, or a bool alone), and everything else, in
// order. Everything after "--" is the command's.
func splitFlags(fs *pflag.FlagSet, args []string) (own, inherited []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(own, args[i:]...), inherited
		}
		var f *pflag.Flag
		hasValue := false
		switch {
		case strings.HasPrefix(a, "--"):
			var name string
			name, _, hasValue = strings.Cut(a[2:], "=")
			f = fs.Lookup(name)
		case strings.HasPrefix(a, "-") && len(a) >= 2:
			f = fs.ShorthandLookup(a[1:2])
			hasValue = len(a) > 2
		}
		if f == nil {
			own = append(own, a)
			continue
		}
		inherited = append(inherited, a)
		if !hasValue && f.NoOptDefVal == "" && i+1 < len(args) {
			i++
			inherited = append(inherited, args[i])
		}
	}
	return own, inherited
}

// wantsHelp reports whether args ask for help before any "--". The exact words
// are matched first. The flag package also reads -h, -help, --h and --help as
// help with a value attached (--help=true, -h=1) and returns flag.ErrHelp for
// them, which core's check turns into its usage: the same set decides here, so
// the command that printed its usage does not then load config and run the
// projection.
func wantsHelp(args []string) bool {
	for i, a := range args {
		switch a {
		case "--":
			args = args[:i]
		case "-h", "--help", "-help":
			return true
		default:
			continue
		}
		break
	}
	return errors.Is(configCheckFlagSet(map[coreconfig.Path]string{}).Parse(args), flag.ErrHelp)
}
