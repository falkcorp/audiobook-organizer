// file: internal/dedup/enqueue_test.go
// guid: 0e7a4c2b-8d31-4f6a-b59e-1c3d7f2a9e64

package dedup

import (
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/stretchr/testify/require"
)

func TestEnqueueCheckBook_StartsTheSingleBookShape(t *testing.T) {
	c := &taskstarttest.Client{}
	require.NoError(t, EnqueueCheckBook(t.Context(), taskstart.New(c.Provider()), "book-1"))
	require.Equal(t, []string{`books.dedup.check-book live {"subjects":[{"type":"book","id":"book-1"}]}`}, c.Lines())
}

func TestEnqueueCheckBook_ReturnsTheStartError(t *testing.T) {
	refused := errors.New("refused")
	c := &taskstarttest.Client{Err: refused}
	require.ErrorIs(t, EnqueueCheckBook(t.Context(), taskstart.New(c.Provider()), "book-1"), refused)
}
