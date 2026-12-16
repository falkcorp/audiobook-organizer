// file: cmd/openapi.go
// guid: 3378d017-83a7-40a7-a0fd-97898d683107

package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/mediacore/app"
	coreconfig "github.com/falkcorp/mediacore/config"
)

var openapiOut string

// openapiCmd is `audiobook-organizer openapi [--out <file>]`: books' OpenAPI
// document (06 §6.4.5 Description.OpenAPI["books"]), built in memory by
// app.Describe over books.Module() and written to <file>, or to standard
// output. Describe runs Register without a store and with no I/O
// (TestDescribeOverBooksDoesNoIO), so this command reads no operator config and
// opens no store: the store path and the state directory it resolves are under
// a temporary directory it removes. An app's command writes only its own
// modules' documents; core's is core/examples/hello's (07 §7.8).
var openapiCmd = &cobra.Command{
	Use:          "openapi",
	Short:        "Write books' OpenAPI document",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	// Defaults only: no config projection, no store, no state directory of the
	// install's (Describe, 06 §6.4.5).
	Annotations: map[string]string{skipAppInitAnnotation: "true"},
	RunE: func(cmd *cobra.Command, _ []string) error {
		return writeBooksOpenAPI(cmd, openapiOut, cmd.OutOrStdout())
	},
}

func init() {
	rootCmd.AddCommand(openapiCmd)
	openapiCmd.Flags().StringVar(&openapiOut, "out", "", "file to write (default: standard output)")
}

// writeBooksOpenAPI describes books and writes its document to path, or to
// stdout when path is empty.
func writeBooksOpenAPI(cmd *cobra.Command, path string, stdout io.Writer) error {
	tmp, err := os.MkdirTemp("", "abo-openapi-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// The state directory is resolved from the environment only (05-config
	// §1.7's pre-boot rule), so the command points it at its own directory.
	if err := os.Setenv(config.SecureStateDirEnv, filepath.Join(tmp, "state")); err != nil {
		return err
	}
	mod := books.Module()
	opts, err := books.Options(mod, books.ServeInputs{
		Server:    server.GetDefaultServerConfig(),
		Telemetry: config.Snapshot(),
		Boot: books.BootInputs{Flags: map[coreconfig.Path]string{
			"core.storage.path": filepath.Join(tmp, "books.pebble"),
		}},
		LogOut: io.Discard,
	})
	if err != nil {
		return err
	}
	d, err := app.Describe(cmd.Context(), opts, mod)
	if err != nil {
		return err
	}
	doc, ok := d.OpenAPI[string(books.ID)]
	if !ok {
		return fmt.Errorf("openapi: Describe returned no %s document", books.ID)
	}
	if path == "" {
		_, err = stdout.Write(doc)
		return err
	}
	if err := os.WriteFile(path, doc, 0o644); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "wrote", path)
	return err
}
