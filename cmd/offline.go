// file: cmd/offline.go
// version: 1.1.0
// guid: deab4331-88da-46d1-b820-c48adf25a336
// last-edited: 2026-11-19

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	"github.com/falkcorp/mediacore/app"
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
// config check once no refusal stopped the load. A var so a test can see it used.
var configCheckProjection = func() error {
	boot, err := rootBootInputs()
	if err != nil {
		return err
	}
	_, err = books.ProjectOperatorSettings(context.Background(), books.Module(), boot)
	return err
}

// errConfigCheckProjection is config check's own refusal for configCheckProjection:
// the error printed above it names the setting, never its value.
var errConfigCheckProjection = errors.New("config check: an operator setting cannot be read as the service reads it, so it would stop at boot")

// errConfigCheckRetiredOperator is config check's own refusal for configCheckRefusal,
// beside core's count of retired names: the settings themselves are printed
// (names only, never a value) above it.
var errConfigCheckRetiredOperator = errors.New("config check: the host sets retired operator settings the service no longer reads, so it would stop at boot")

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
						if name == configCheckName && operatorRefusal == nil && runErr == nil {
							// Nothing refused and core found nothing: run the
							// projection the boot runs after both, so a value it
							// cannot read is reported here, not first by serve.
							if perr := configCheckProjection(); perr != nil {
								// Printed once, here, beside core's report; the error
								// returned is the count line alone, as for a refusal.
								runErr = errConfigCheckProjection
								if _, werr := fmt.Fprintln(cmd.OutOrStdout(), perr); werr != nil {
									runErr = errors.Join(runErr, werr)
								}
							}
						}
						if operatorRefusal != nil {
							if _, werr := fmt.Fprintln(cmd.OutOrStdout(), operatorRefusal); werr != nil {
								runErr = errors.Join(runErr, werr)
							}
							runErr = errors.Join(runErr, errConfigCheckRetiredOperator)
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

// wantsHelp reports whether args ask for help before any "--".
func wantsHelp(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "-h", "--help", "-help":
			return true
		}
	}
	return false
}
