// file: internal/server/handlers/opaccess/user_text_test.go
// guid: 91e4b7d2-6c38-4a15-b0f9-5d2a8c13e764

package opaccess

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
)

// UserText leaves free text alone for a caller with users.manage, and for any
// caller when the text names no user; otherwise it replaces the text whole. An
// unwired check holds nothing, so such text is withheld.
func TestReader_UserText(t *testing.T) {
	const naming = "merge failed: user_id=01INVENTEDOWNER0000000000A could not be moved"
	const plain = "scan of Year One failed: disk full"
	view := []auth.Permission{auth.PermLibraryView}
	users := []auth.Permission{auth.PermLibraryView, auth.PermUsersManage}

	c, _ := ctxHolding()
	r := NewRepairs(fixers{}, noOps, holdsOnly(view...)).For(c)
	require.Equal(t, activity.WithheldUserText, r.UserText(naming))
	require.Equal(t, plain, r.UserText(plain))
	require.Empty(t, r.UserText(""))

	c, _ = ctxHolding()
	r = NewRepairs(fixers{}, noOps, holdsOnly(users...)).For(c)
	require.Equal(t, naming, r.UserText(naming), "users.manage reads it whole")

	c, _ = ctxHolding()
	require.Equal(t, activity.WithheldUserText, NewRepairs(fixers{}, noOps, nil).For(c).UserText(naming), "nil holds")
	require.Equal(t, activity.WithheldUserText, (*Repairs)(nil).For(c).UserText(naming), "nil access")
}

// Text naming a book hidden from the caller is blank for them and whole for
// whoever manages users, and a check with no such rule blanks nothing.
func TestReader_UserText_HiddenBooks(t *testing.T) {
	names := func(_ context.Context, text string) bool { return strings.Contains(text, "Invented Diary") }
	const line = "cannot read Invented Diary"
	read := func(perms ...auth.Permission) *Reader {
		c, _ := ctxHolding()
		return NewRepairs(fixers{}, noOps, holdsOnly(perms...)).WithHiddenBooks(names).For(c)
	}
	require.Empty(t, read(auth.PermLibraryView).UserText(line))
	require.Equal(t, "cannot read it", read(auth.PermLibraryView).UserText("cannot read it"))
	require.True(t, read(auth.PermLibraryView).NamesHiddenBook("fine", line))
	require.Equal(t, line, read(auth.PermLibraryView, auth.PermUsersManage).UserText(line))
	c, _ := ctxHolding()
	require.Equal(t, line, NewRepairs(fixers{}, noOps, holdsOnly(auth.PermLibraryView)).For(c).UserText(line))
	require.False(t, (*Repairs)(nil).For(c).NamesHiddenBook(line))
}
