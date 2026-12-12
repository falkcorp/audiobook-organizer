// file: internal/books/store/language_normalize_test.go
// guid: 0d1dff3c-2462-420b-9a1c-46fe53e9c13d

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Every book write stores one spelling of the language (langnorm.Name): the
// prod census of 2026-12-12 found english/en/English/eng/XXX side by side.
func TestBookLanguage_NormalizedOnCreateAndUpdate(t *testing.T) {
	p, err := NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	p.WaitForWarmup()

	b, err := p.CreateBook(&Book{Title: "a", Language: new("english")})
	require.NoError(t, err)
	got, err := p.GetBookByID(b.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Language)
	require.Equal(t, "English", *got.Language)

	got.Language = new("XXX")
	_, err = p.UpdateBook(got.ID, got)
	require.NoError(t, err)
	got, err = p.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Nil(t, got.Language, "a placeholder names no language")

	got.Language = new("deu")
	_, err = p.UpdateBook(got.ID, got)
	require.NoError(t, err)
	got, err = p.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Equal(t, "German", *got.Language)

	got.Language = new("Klingon")
	_, err = p.UpdateBook(got.ID, got)
	require.NoError(t, err)
	got, err = p.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Equal(t, "Klingon", *got.Language, "an unknown language is kept")
}
