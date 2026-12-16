// file: cmd/openapi_test.go
// guid: f1ea972a-65d4-41e0-b13a-f855ab0b7e3a

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// TestOpenAPI_WritesTheBooksDocument: `audiobook-organizer openapi --out`
// writes books' OpenAPI 3.1 document from app.Describe (06 §6.4.5), and
// leaves no temporary directory behind.
func TestOpenAPI_WritesTheBooksDocument(t *testing.T) {
	t.Setenv(config.SecureStateDirEnv, "")
	config.ResetStateDirForTest()
	t.Cleanup(config.ResetStateDirForTest)
	out := filepath.Join(t.TempDir(), "books.json")
	var stdout bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	require.NoError(t, writeBooksOpenAPI(cmd, out, &stdout))
	require.Contains(t, stdout.String(), "wrote "+out)

	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	var doc struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title string `json:"title"`
		} `json:"info"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.Equal(t, "3.1.0", doc.OpenAPI)
	require.Equal(t, "books", doc.Info.Title)

	state := os.Getenv(config.SecureStateDirEnv)
	require.NotEmpty(t, state, "the command did not point the state directory at its own")
	_, err = os.Stat(filepath.Dir(state))
	require.ErrorIs(t, err, os.ErrNotExist, "the command left its temporary directory behind")
}
