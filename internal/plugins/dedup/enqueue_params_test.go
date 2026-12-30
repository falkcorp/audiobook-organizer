// file: internal/plugins/dedup/enqueue_params_test.go
// guid: 1251dfd4-7c14-4b92-830e-e7016efd042a

package dedup

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/entity"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// The params EnqueueCheckBook sends name the book to the kind that reads them.
// It used to send {"book_id":...}, in which the kind finds no subject, so core
// refused every start and the check was lost.
func TestEnqueueCheckBook_ParamsNameTheBookToTheKind(t *testing.T) {
	c := &taskstarttest.Client{}
	require.NoError(t, dedupengine.EnqueueCheckBook(t.Context(), taskstart.New(c.Provider()), "book-1"))
	require.Len(t, c.Lines(), 1)
	params, ok := strings.CutPrefix(c.Lines()[0], string(checkBookKind)+" live ")
	require.True(t, ok, c.Lines()[0])

	refs, err := checkBookRefs(json.RawMessage(params))
	require.NoError(t, err)
	require.Equal(t, []entity.Ref{{Module: "books", Kind: "books", ID: "book-1"}}, refs)
}
