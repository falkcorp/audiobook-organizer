// file: internal/server/handlers/opaccess/repairs_test.go
// guid: 7e3a9d15-48bc-4f02-b6a1-0d9c5f8e2b74

package opaccess

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// scopedFixer is a repairs.Fixer that asks for its own permissions
// (repairs.PermissionScoped); only RequiredPermissions is ever called.
type scopedFixer struct {
	repairs.Fixer
	perms []auth.Permission
}

func (f scopedFixer) RequiredPermissions() []auth.Permission { return f.perms }

type fixers map[string]repairs.Fixer

func (m fixers) Get(id string) (repairs.Fixer, bool) { f, ok := m[id]; return f, ok }

func ctxHolding() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/x", nil)
	return c, w
}

func holdsOnly(held ...auth.Permission) func(*gin.Context, auth.Permission) bool {
	return func(_ *gin.Context, p auth.Permission) bool {
		return slices.Contains(held, p)
	}
}

func TestReader_MayRead(t *testing.T) {
	reg := fixers{
		"plain":  scopedFixer{}, // default: library.edit_metadata
		"scoped": scopedFixer{perms: []auth.Permission{auth.PermSettingsManage, auth.PermLibraryEditMetadata}},
	}
	row := func(def, params string, result *string) *database.OperationV2Row {
		return &database.OperationV2Row{ID: "op", DefID: def, Params: params, ResultData: result}
	}
	view := []auth.Permission{auth.PermLibraryView}
	edit := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata}
	admin := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermSettingsManage}
	everything := auth.All() // the admin role

	for name, tc := range map[string]struct {
		row  *database.OperationV2Row
		held []auth.Permission
		want bool
	}{
		"non-repairs op, viewer":         {row("library.scan", `{}`, nil), view, true},
		"no row":                         {nil, view, true},
		"plan, fixer in params, viewer":  {row(repairs.PlanOpID, `{"fixer_id":"plain"}`, nil), view, false},
		"plan, fixer in params, editor":  {row(repairs.PlanOpID, `{"fixer_id":"plain"}`, nil), edit, true},
		"apply, fixer in result only":    {row(repairs.ApplyOpID, `{}`, new(`{"fixer_id":"plain"}`)), edit, true},
		"apply, fixer in result, viewer": {row(repairs.ApplyOpID, ``, new(`{"fixer_id":"plain"}`)), view, false},
		"scoped fixer, editor":           {row(repairs.ApplyOpID, `{"fixer_id":"scoped"}`, nil), edit, false},
		"scoped fixer, admin":            {row(repairs.ApplyOpID, `{"fixer_id":"scoped"}`, nil), admin, true},
		"params win over result":         {row(repairs.ApplyOpID, `{"fixer_id":"plain"}`, new(`{"fixer_id":"scoped"}`)), edit, true},
		"no fixer anywhere, admin":       {row(repairs.ApplyOpID, `{}`, new(`{}`)), admin, false},
		"unparseable params and result":  {row(repairs.ApplyOpID, `not json`, new(`also not`)), admin, false},
		"unknown fixer, editor":          {row(repairs.ApplyOpID, `{"fixer_id":"gone"}`, nil), edit, false},
		// A fixer this build does not know needs every permission: a custom
		// role with settings.manage but not users.manage (which
		// master-list-import names) is refused.
		"unknown fixer, settings.manage without users.manage": {row(repairs.ApplyOpID, `{"fixer_id":"gone"}`, nil), admin, false},
		"unknown fixer, admin":                                {row(repairs.ApplyOpID, `{"fixer_id":"gone"}`, nil), everything, true},
	} {
		c, _ := ctxHolding()
		got := NewRepairs(reg, holdsOnly(tc.held...)).For(c).MayRead(tc.row)
		require.Equal(t, tc.want, got, name)
	}
}

// A fixer the owner retired (2026-11-05) is no longer registered, but the
// operations it ran stay in the history. They keep the scope the fixer had
// (library.edit_metadata), so an editor can still read and revert them; an id
// that was never listed stays fail-closed (admin only), as before.
func TestReader_RetiredFixersKeepTheirScope(t *testing.T) {
	reg := fixers{"plain": scopedFixer{}} // none of the retired ids is registered
	view := []auth.Permission{auth.PermLibraryView}
	edit := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata}
	for _, id := range []string{
		"maintenance.normalize-letter-l-ordinals",
		"maintenance.relink-stale-series",
		"dedup.split-books",
	} {
		apply := &database.OperationV2Row{ID: "op-apply", DefID: repairs.ApplyOpID, Params: `{"fixer_id":"` + id + `"}`}
		meta := &database.OperationChange{ChangeType: "metadata_update", Source: id}
		move := &database.OperationChange{ChangeType: undo.ChangeTypeBookFileMove, Source: id}

		c, _ := ctxHolding()
		editor := NewRepairs(reg, holdsOnly(edit...)).For(c)
		require.True(t, editor.MayRead(apply), "%s: an editor reads its past apply", id)
		// A row stamped with an unregistered Source is not scoped to a fixer
		// (MayUndoChange), so it was readable before and still is.
		require.True(t, editor.MayReadChange(meta), "%s: an editor reads its history rows", id)
		require.True(t, editor.MayUndoChange(move), "%s: an editor reverts its file move", id)

		c, _ = ctxHolding()
		viewer := NewRepairs(reg, holdsOnly(view...)).For(c)
		require.False(t, viewer.MayRead(apply), "%s: a viewer still may not", id)
	}

	c, _ := ctxHolding()
	require.False(t, NewRepairs(reg, holdsOnly(edit...)).For(c).MayRead(
		&database.OperationV2Row{ID: "op", DefID: repairs.ApplyOpID, Params: `{"fixer_id":"maintenance.never-listed"}`}),
		"an unlisted unregistered id stays admin-only")
}

// A check the server did not wire, or one with no fixer registry, refuses every
// repairs op and leaves every other op alone.
func TestReader_FailsClosedWhenUnwired(t *testing.T) {
	apply := &database.OperationV2Row{ID: "op", DefID: repairs.ApplyOpID, Params: `{"fixer_id":"plain"}`}
	scan := &database.OperationV2Row{ID: "op", DefID: "library.scan"}
	all := holdsOnly(auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermSettingsManage)
	c, w := ctxHolding()
	for name, a := range map[string]*Repairs{
		"nil check":    nil,
		"nil fixers":   NewRepairs(nil, all),
		"nil holds":    NewRepairs(fixers{"plain": scopedFixer{}}, nil),
		"zero checker": {},
	} {
		require.False(t, a.For(c).MayRead(apply), name)
		require.True(t, a.For(c).MayRead(scan), name)
	}
	require.False(t, (*Repairs)(nil).For(c).Require(apply))
	require.Equal(t, http.StatusForbidden, w.Code)
}

// The verdict for a fixer is asked once per request, not once per row.
func TestReader_AsksOncePerFixer(t *testing.T) {
	asked := 0
	a := NewRepairs(fixers{"plain": scopedFixer{}}, func(*gin.Context, auth.Permission) bool { asked++; return true })
	c, _ := ctxHolding()
	r := a.For(c)
	row := &database.OperationV2Row{DefID: repairs.PlanOpID, Params: `{"fixer_id":"plain"}`}
	for range 50 {
		require.True(t, r.MayRead(row))
	}
	require.Equal(t, 1, asked)
}

// MayReadChange: a row whose Source is a registered fixer is scoped to that
// fixer; a user-data row (undo.IsUserDataChangeType) also needs users.manage, and
// every permission when its fixer is unknown or unnamed; every other row,
// including one whose Source is a v3 op definition id, is readable.
func TestReader_MayReadChange(t *testing.T) {
	reg := fixers{
		"plain":  scopedFixer{}, // default: library.edit_metadata
		"scoped": scopedFixer{perms: []auth.Permission{auth.PermSettingsManage, auth.PermLibraryEditMetadata}},
	}
	change := func(changeType, source string) *database.OperationChange {
		return &database.OperationChange{ID: "c", OperationID: "op-gone", BookID: "b", ChangeType: changeType, Source: source}
	}
	userState := undo.ChangeTypeUserBookStateSet
	follow := undo.ChangeTypeUserStateFollow
	content := undo.ChangeTypeUserContentFollow
	view := []auth.Permission{auth.PermLibraryView}
	edit := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata}
	settings := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermSettingsManage}
	// A custom role that may manage users and edit metadata, nothing else.
	editUsers := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermUsersManage}
	everything := auth.All()

	for name, tc := range map[string]struct {
		ch   *database.OperationChange
		held []auth.Permission
		want bool
	}{
		"nil row":                              {nil, view, true},
		"unstamped metadata row, viewer":       {change("metadata_update", ""), view, true},
		"v3 def id as source, viewer":          {change("metadata_update", "library.scan"), view, true},
		"removed fixer's metadata row, viewer": {change("metadata_update", "gone"), view, true},
		"fixer's metadata row, viewer":         {change("metadata_update", "plain"), view, false},
		"fixer's metadata row, editor":         {change("metadata_update", "plain"), edit, true},
		"scoped fixer's row, editor":           {change("file_move", "scoped"), edit, false},
		"scoped fixer's row, settings":         {change("file_move", "scoped"), settings, true},

		// User data is admin data: users.manage on top of the fixer's
		// permissions, whoever may run the fixer.
		"user state, fixer, viewer":                       {change(userState, "plain"), view, false},
		"user state, fixer, editor":                       {change(userState, "plain"), edit, false},
		"user state, fixer, editor with users.manage":     {change(userState, "plain"), editUsers, true},
		"user state, fixer, admin":                        {change(userState, "plain"), everything, true},
		"user state, unknown fixer, settings":             {change(userState, "gone"), settings, false},
		"user state, unknown fixer, users.manage":         {change(userState, "gone"), editUsers, false},
		"user state, unknown fixer, admin":                {change(userState, "gone"), everything, true},
		"user state, no source, settings":                 {change(userState, ""), settings, false},
		"user state, no source, admin":                    {change(userState, ""), everything, true},
		"user state, v3 def id as source, editor":         {change(userState, "library.scan"), edit, false},
		"follow, no source, viewer":                       {change(follow, ""), view, false},
		"follow, no source, editor":                       {change(follow, ""), edit, false},
		"follow, no source, users.manage without all":     {change(follow, ""), editUsers, false},
		"follow, no source, admin":                        {change(follow, ""), everything, true},
		"follow, removed fixer, viewer":                   {change(follow, "gone"), view, false},
		"follow, removed fixer, editor":                   {change(follow, "gone"), edit, false},
		"follow, removed fixer, admin":                    {change(follow, "gone"), everything, true},
		"follow, registered fixer, viewer":                {change(follow, "plain"), view, false},
		"follow, registered fixer, editor":                {change(follow, "plain"), edit, false},
		"follow, registered fixer, editor with users.mgr": {change(follow, "plain"), editUsers, true},
		"follow, registered fixer, admin":                 {change(follow, "plain"), everything, true},
		"content follow, no source, viewer":               {change(content, ""), view, false},
		"content follow, registered fixer, editor":        {change(content, "plain"), edit, false},
		"content follow, registered fixer, admin":         {change(content, "plain"), everything, true},
		"owner apply note, registered fixer, editor":      {change(undo.ChangeTypeRepairOwnerApply, "plain"), edit, false},
	} {
		c, _ := ctxHolding()
		got := NewRepairs(reg, holdsOnly(tc.held...)).For(c).MayReadChange(tc.ch)
		require.Equal(t, tc.want, got, name)
	}
}

// MayUndoChange is the predicate the undo report and the revert both apply, and
// MayReadChange is the same one: a row that carries one user's own data needs
// users.manage on top of the fixer's permissions, because undoing it writes
// another user's listening state back. An editor who may run the fixer is
// refused its user-data rows (the revert used to let him undo them).
func TestReader_MayUndoChange(t *testing.T) {
	reg := fixers{"plain": scopedFixer{}}
	view := []auth.Permission{auth.PermLibraryView}
	edit := []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata}
	editUsers := append([]auth.Permission{auth.PermUsersManage}, edit...)
	for name, tc := range map[string]struct {
		ch   *database.OperationChange
		held []auth.Permission
		want bool
	}{
		"stamped follow, editor":            {&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow, Source: "plain"}, edit, false},
		"stamped follow, editor+users":      {&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow, Source: "plain"}, editUsers, true},
		"stamped content follow, editor":    {&database.OperationChange{ChangeType: undo.ChangeTypeUserContentFollow, Source: "plain"}, edit, false},
		"stamped file move, editor":         {&database.OperationChange{ChangeType: undo.ChangeTypeBookFileMove, Source: "plain"}, edit, true},
		"stamped follow, viewer":            {&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow, Source: "plain"}, view, false},
		"unstamped follow, no op, editor":   {&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow, OperationID: "op-gone"}, edit, false},
		"removed fixer's follow, editor":    {&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow, Source: "gone"}, edit, false},
		"unstamped metadata, no op, viewer": {&database.OperationChange{ChangeType: "metadata_update", OperationID: "op-gone"}, view, true},
	} {
		c, _ := ctxHolding()
		r := NewRepairs(reg, holdsOnly(tc.held...)).For(c)
		require.Equal(t, tc.want, r.MayUndoChange(tc.ch), name)
	}
}

// users.manage is asked once per request however many rows are checked.
func TestReader_MayReadChangeAsksUsersManageOnce(t *testing.T) {
	askedUsers := 0
	holds := func(_ *gin.Context, p auth.Permission) bool {
		if p == auth.PermUsersManage {
			askedUsers++
		}
		return true
	}
	c, _ := ctxHolding()
	r := NewRepairs(fixers{"plain": scopedFixer{}}, holds).For(c)
	for range 40 {
		require.True(t, r.MayReadChange(&database.OperationChange{Source: "plain", ChangeType: "metadata_update"}))
		require.True(t, r.MayReadChange(&database.OperationChange{Source: "plain", ChangeType: undo.ChangeTypeUserStateFollow}))
	}
	require.Equal(t, 1, askedUsers)
}

// Unwired, a journal row that could be Repairs data (user data, or any
// stamped Source, since which Sources are fixers is unknown) is refused and an
// unstamped row is not.
func TestReader_MayReadChangeFailsClosedWhenUnwired(t *testing.T) {
	all := holdsOnly(auth.All()...)
	c, _ := ctxHolding()
	for name, a := range map[string]*Repairs{
		"nil check":    nil,
		"nil fixers":   NewRepairs(nil, all),
		"nil holds":    NewRepairs(fixers{"plain": scopedFixer{}}, nil),
		"zero checker": {},
	} {
		r := a.For(c)
		require.False(t, r.MayReadChange(&database.OperationChange{ChangeType: undo.ChangeTypeUserBookStateSet, Source: "plain"}), name)
		require.False(t, r.MayReadChange(&database.OperationChange{ChangeType: undo.ChangeTypeUserBookStateSet}), name)
		require.False(t, r.MayReadChange(&database.OperationChange{ChangeType: "metadata_update", Source: "plain"}), name)
		require.False(t, r.MayReadChange(&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow}), name)
		require.False(t, r.MayUndoChange(&database.OperationChange{ChangeType: undo.ChangeTypeUserStateFollow}), name)
		require.True(t, r.MayReadChange(&database.OperationChange{ChangeType: "metadata_update"}), name)
	}
}

// ReadableChanges keeps the readable rows in order and never answers nil.
func TestReader_ReadableChanges(t *testing.T) {
	a := NewRepairs(fixers{"plain": scopedFixer{}}, holdsOnly(auth.PermLibraryView))
	c, _ := ctxHolding()
	r := a.For(c)
	require.NotNil(t, r.ReadableChanges(nil))
	in := []*database.OperationChange{
		{ID: "1", ChangeType: "metadata_update"},
		{ID: "2", ChangeType: undo.ChangeTypeUserBookStateSet, Source: "plain"},
		{ID: "3", ChangeType: "file_move", Source: "library.scan"},
		{ID: "4", ChangeType: "file_move", Source: "plain"},
	}
	var ids []string
	for _, ch := range r.ReadableChanges(in) {
		ids = append(ids, ch.ID)
	}
	require.Equal(t, []string{"1", "3"}, ids)
}

// The fixer-level verdict the event broker carries on a message: a fixer id of
// a non-repairs def is never asked about, and an empty fixer of a repairs def is
// refused.
func TestReader_MayReadFixer(t *testing.T) {
	a := NewRepairs(fixers{"plain": scopedFixer{}}, holdsOnly(auth.PermLibraryEditMetadata))
	c, _ := ctxHolding()
	r := a.For(c)
	require.True(t, r.MayReadFixer("library.scan", ""))
	require.False(t, r.MayReadFixer(repairs.ApplyOpID, ""))
	require.True(t, r.MayReadFixer(repairs.ApplyOpID, "plain"))
	require.False(t, r.MayReadFixer(repairs.PlanOpID, "gone"))
}

// TestReader_ReadableLegacyOps: a row of the retired v1 table states no params,
// so a Repairs row's fixer comes from its stored result alone.
func TestReader_ReadableLegacyOps(t *testing.T) {
	reg := fixers{"plain": scopedFixer{}, "scoped": scopedFixer{perms: []auth.Permission{auth.PermSettingsManage}}}
	ops := []database.Operation{
		{ID: "scan", Type: "library.scan"},
		{ID: "plain", Type: repairs.ApplyOpID, ResultData: new(`{"fixer_id":"plain"}`)},
		{ID: "scoped", Type: repairs.PlanOpID, ResultData: new(`{"fixer_id":"scoped"}`)},
		{ID: "nofixer", Type: repairs.ApplyOpID},
		{ID: "garbled", Type: repairs.ApplyOpID, ResultData: new(`not json`)},
	}
	ids := func(in []database.Operation) []string {
		out := []string{}
		for _, o := range in {
			out = append(out, o.ID)
		}
		return out
	}
	c, _ := ctxHolding()
	viewer := NewRepairs(reg, holdsOnly(auth.PermLibraryView)).For(c)
	require.Equal(t, []string{"scan"}, ids(viewer.ReadableLegacyOps(ops)))
	edit := NewRepairs(reg, holdsOnly(auth.PermLibraryView, auth.PermLibraryEditMetadata)).For(c)
	require.Equal(t, []string{"scan", "plain"}, ids(edit.ReadableLegacyOps(ops)))
	all := NewRepairs(reg, holdsOnly(auth.All()...)).For(c)
	require.Equal(t, []string{"scan", "plain", "scoped"}, ids(all.ReadableLegacyOps(ops)))
	require.NotNil(t, viewer.ReadableLegacyOps(nil))
}

// TestReader_MayReadEveryRepairsOp: only a caller holding every permission there
// is (what an unregistered fixer needs) may read every Repairs operation, and an
// unwired check fails closed. A narrower caller is refused even when they hold
// every permission of the fixers that happen to be registered.
func TestReader_MayReadEveryRepairsOp(t *testing.T) {
	reg := fixers{"plain": scopedFixer{}, "scoped": scopedFixer{perms: []auth.Permission{auth.PermSettingsManage}}}
	c, _ := ctxHolding()
	require.True(t, NewRepairs(reg, holdsOnly(auth.All()...)).For(c).MayReadEveryRepairsOp())
	require.False(t, NewRepairs(reg, holdsOnly(auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermSettingsManage)).For(c).MayReadEveryRepairsOp())
	require.False(t, NewRepairs(reg, holdsOnly(auth.PermLibraryView)).For(c).MayReadEveryRepairsOp())
	var unwired *Repairs
	require.False(t, unwired.For(c).MayReadEveryRepairsOp())
	var nilReader *Reader
	require.False(t, nilReader.MayReadEveryRepairsOp())
}
