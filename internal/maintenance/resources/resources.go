// file: internal/maintenance/resources/resources.go
// guid: 511262bb-c287-4138-a7ee-7566c9543e3b

// Package resources is the ONE method-to-resource table of the native
// maintenance kinds: for a store (or writer) method name, everything that method
// can write, as bookres resource kinds.
//
// It lives in its own leaf package, importing only bookres, so the two families
// of native kinds can read the same rows without importing each other:
// internal/plugins/maintenance (the converted groups, through t6WriterResources)
// and internal/maintenance/jobs (the legacy jobs' kinds, through jobWrites).
// Before it moved here the jobs kept a hand-written second list that disagreed
// with the table (stack review M2, 2026-11-15); every store write method a job
// reaches now has a row here, so the jobs keep no resource of their own.
package resources

import (
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
)

// Union is the sorted, de-duplicated union of the given rows, as a new
// non-nil slice.
func Union(rows ...[]bookres.Resource) []bookres.Resource {
	out := []bookres.Resource{}
	for _, row := range rows {
		for _, r := range row {
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Table builds the method-to-resource table: the base rows, then the composites
// derived from them. Every call returns a fresh map of fresh rows.
//
// THE RULE. A row lists EVERYTHING its store method can write, through its whole
// call chain, whoever calls it. A row is never narrowed to what one caller's
// closure happens to touch: ModifyBook is the same row for duration-backfill (it
// sets Duration only), folder-cover (cover fields) and a title edit, and
// RecomputeBookAggregates, which reaches ModifyBook, is the same row as
// ModifyBook. The store decides per call what it stages (the stale stamp, the
// ident: rows), a declaration cannot know that ahead of the call, and the
// admission gate cannot detect an under-declared kind
// (it compares DECLARED write sets, core/internal/executor/dispatch.go, and the
// writer checks one tag per Do), so a row errs wide. The cost is coarser
// exclusion, never a missed one; narrowing a method needs the store to guarantee
// the narrower write, not a caller's closure.
//
// Consequence worth knowing: every kind that calls ModifyBook, UpdateBook,
// RecomputeBookAggregates, SetLibraryStateOrganized, a CarryState method, or a
// file-row method that recomputes the books aggregate declares the whole book
// write (books, metadata_cache, indexes). Applying the rule widened 25 kinds by
// one to three resources each (authors, metadata_cache, indexes;
// docs/agent-tasks/platform-core/seams.d/F5-10.md lists them); F5-18j took
// authors back out of the book row when the store stopped staging the
// author_books_legacy: rows (seams.d/F5-18j.md).
//
// This is the ONE method-to-resource table of the six converted maintenance
// groups (F5-07 .. F5-11 and F5-06's authority build) and of the legacy jobs
// (jobs.jobWrites). Every
// recording spy, every Effects test and F5-18's gated writers read a row of it
// by method name; no group keeps a table of its own. Before the integration
// stack each group typed its own rows, and the rows disagreed (ModifyBook was
// {books} in five groups and {books, metadata_cache} in F5-10; SetRaw is three
// different key families; the file-row methods wrote or did not write the books
// aggregate depending on who asked), so a kind could declare less than the store
// writes and nothing compared the tables.
//
// Traced rows (the chains are in docs/agent-tasks/platform-core/seams.d/F5-10.md
// and the seams files of the other groups):
//
//   - ModifyBook, UpdateBook: the books row; the stale stamp on metadata_cache:<id>
//     when the write changes the book's search identity (title or author id;
//     SearchIdentityChanged, an AuthorID going from nil to set counts, and the
//     ASIN replacement stamps it too); the ident: rows the store stages when the
//     identity, the ASIN or the book-side identification inputs (review status,
//     primary flag, trash, quarantine) change. BOOKW below is that row. It holds
//     no authors: the store wrote an author_books_legacy:<author>:<book> row on
//     every call where AuthorID was set until F5-18j, and since then no UPDATE
//     of a book touches an author_, author: or book_authors: key (the credit
//     list is written by its own methods: SetBookAuthors, ModifyBookAuthors,
//     ModifyBookCredits; TestBookWrites_TouchNoAuthorsFamilyKey in
//     internal/books/store pins it per method). CREATE is the one book write
//     that does: CreateBook stages the book_authors:<id> row and its
//     author_books: keys in its own batch, so its row declares authors
//     (see the CreateBook row below).
//   - ident: is `indexes`. The ident: family is the identification driver's derived
//     state (ident_state.go), the same set RebuildIdentIndex rebuilds, so every
//     method that stages it declares `indexes`: CreateBook, ModifyBook, UpdateBook,
//     DeleteBook, MergeBooks (MarkIdentDirtyBestEffort), DeleteMetadataCache
//     (commitMetadataCacheWrite) and ModifyBookCredits (updateBookLockedMode).
//     F5-10's store-diff table and its vocabulary comment filed ident: under
//     `books` until the stack settled this; F5-07, F5-09 and F5-11 always said
//     `indexes`.
//   - The file-row methods that notify the aggregate recompute (CreateBookFile,
//     UpdateBookFile, UpdateBookFiles, ModifyBookFile,
//     ModifyBookFileReportingRecompute, SetBookFileHash,
//     MoveBookFilesToBook(Bulk), DeleteBookFilesByIDs, BatchCreateBookFiles) are
//     book_files plus BOOKW (notifyBookFileChange -> RecomputeBookAggregates ->
//     ModifyBook). SetBookFileHash recomputes only when the hash can change an
//     equality between two rows of the book; the row is conservative. The intro
//     and timeout methods and ModifyBookFileDeferAggregates leave the aggregate to
//     the caller and are book_files only.
//   - RecomputeBookAggregates calls ModifyBook with a closure that only moves the
//     aggregate fields (duration, size, counts). Those are not search identity,
//     so today it stamps no cache and stages no ident: rows. Per THE RULE it
//     carries the whole ModifyBook row: that is a guarantee the store does not
//     make for the method, only a fact about this closure.
//
// Composite rows, the group-level writer methods whose chain is several store
// calls, are built from the base rows here, so a base row that widens widens
// every composite that reaches it (addComposites).
//
// An empty row is a method that writes nothing itself: it runs a closure whose
// write arrives as its own method call, drops an in-memory cache, or only reads.
// It is written as an explicit empty list, never left nil.
//
// A tasks.Write carries one resource per Do (core/tasks/writer.go), so a row of
// several resources is a contract F5-18's writers must meet by naming every
// resource of the row in one call; seams.d/F5-10.md records it as an F5-18
// obligation.
//
// Qualified names: a method name that means a different key family on different
// writer interfaces is split by family (SetRaw/authority_lists, SetRaw/cover_text,
// SetRaw/user_state). A group's view maps its interface's method to the qualified
// row with the rename argument of t6WriterView (internal/plugins/maintenance).
func Table() map[string][]bookres.Resource {
	// bookW is everything ModifyBook can write (THE RULE above): the books row,
	// the stale stamp (metadata_cache) and the ident: rows (indexes). Every method
	// that reaches ModifyBook carries it whole. No authors since F5-18j: the
	// store no longer stages author_books_legacy: rows (see the traced rows).
	bookW := []bookres.Resource{bookres.Books, bookres.MetadataCache, bookres.Indexes}
	// fileRow is a file-row method that recomputes the books aggregate: its own
	// book_files row plus BOOKW.
	fileRow := Union([]bookres.Resource{bookres.BookFiles}, bookW)
	rows := map[string][]bookres.Resource{
		// --- book rows and their derived state -----------------------------
		// CreateBook stages the ident: rows and the author credit row it derives
		// from Book.Authors or AuthorID (book_authors:<id> and the author_books:
		// keys, the authors resource, the same batch SetBookAuthors writes); a new
		// book has no cache row to stamp and, since F5-18j, no author_books_legacy:
		// row.
		"CreateBook":              {bookres.Books, bookres.Indexes, bookres.Authors},
		"ModifyBook":              bookW,
		"UpdateBook":              bookW,
		"RecomputeBookAggregates": bookW,
		"SaveChaptersForBook":     {bookres.Books},
		// ModifyBook with the UpdatedAt stamp left alone: the same chain, so the same row.
		"ModifyBookPreservingUpdatedAt": bookW,
		// PruneBookSnapshots deletes the book_ver:<id>:<nanos> snapshot rows, which
		// the store-diff vocabulary files under books.
		"PruneBookSnapshots": {bookres.Books},
		// The book write, plus the merge redirect of a book it makes visible and the
		// pending user-state repairs onto that survivor (merge.MakeListed).
		"SetLibraryStateOrganized": Union(bookW, []bookres.Resource{bookres.SyncIdentity, bookres.UserState}),
		// DeleteBook removes the book's author links, field-state row, embedding
		// and dedup candidates and metadata cache with the book row (and its
		// user_tag:book: rows, the only listening-state key it deletes); deleteBook
		// stages the ident: rows.
		"DeleteBook":          {bookres.Books, bookres.Authors, bookres.FieldStates, bookres.Embeddings, bookres.MetadataCache, bookres.UserState, bookres.Indexes},
		"DeleteMetadataCache": {bookres.MetadataCache, bookres.Indexes},
		// MergeBooks: ModifyBook / SoftDeleteBook on every member (the whole bookW
		// row: its closures set no Title, AuthorID or ASIN today, so no cache is
		// stamped today, but the method calls ModifyBook and THE RULE gives it the
		// ModifyBook row), the losers' external ids, their listening state
		// following the survivor, their sync ids and redirects, the undo journal
		// and the sibling-move journal, and MarkIdentDirtyBestEffort.
		"MergeBooks": Union(bookW, []bookres.Resource{bookres.ExternalIDs, bookres.UserState, bookres.SyncIdentity, bookres.Operations}),
		// The clone creates the copy (CreateBook: books, ident:), copies the
		// source's credit list (SetBookAuthors: authors), creates its files
		// (book_files, and the bytes: files), hands over the source's sync id and
		// listening state, and journals the clone. Its rollback runs DeleteBook on
		// the new id, which also removes the field-state row, the embedding and the
		// metadata cache.
		"CloneBookIntoLibrary": {bookres.Books, bookres.BookFiles, bookres.Files, bookres.Authors, bookres.UserState, bookres.SyncIdentity, bookres.Operations, bookres.Indexes, bookres.MetadataCache, bookres.FieldStates, bookres.Embeddings},
		// updateBookLockedMode: the books row, the junction (authors), the stale
		// stamp and the ident: rows.
		"ModifyBookCredits": {bookres.Books, bookres.Authors, bookres.MetadataCache, bookres.Indexes},
		// The carry moves listening state (user_state), follows the absorbed
		// book's sync id onto the survivor (sync_identity) and, when the loser was
		// finished, stamps the play-count mark on the winner's book row through
		// ModifyBook (the whole bookW row).
		"CarryStateBeforeHardDelete": Union(bookW, []bookres.Resource{bookres.UserState, bookres.SyncIdentity}),
		"CarryStateBetweenLiveBooks": Union(bookW, []bookres.Resource{bookres.UserState, bookres.SyncIdentity}),
		"CarryStateThenHardDelete":   Union(bookW, []bookres.Resource{bookres.UserState, bookres.SyncIdentity}),
		"HardDeleteWithoutUserState": {},
		// fs-regroup-xml's retire: carries a retired shell's listening state
		// and sync identity onto the book it is retired into
		// (merge.FollowAbsorbedJournaled: position, progress and bookmark rows,
		// the pending-repair record, the sync-item redirect) and journals the
		// user_state_follow row its revert reads. It never writes a book row.
		"FollowRetiredShell": {bookres.UserState, bookres.SyncIdentity, bookres.Operations},
		// --- narrators, authors, credits --------------------------------------
		"CreateNarrator":   {bookres.Books},
		"DeleteNarrator":   {bookres.Books},
		"SetBookNarrators": {bookres.Books},
		"AddAuthorASIN":    {bookres.Authors}, // author row and author_asin reverse index
		"CreateAuthor":     {bookres.Authors},
		// CreateSeries writes series:<id> and its series:name: index row in one batch
		// (and the in-memory series index); it takes no book lock and writes no book.
		"CreateSeries": {bookres.Series},
		// DeleteSeries removes series:<id> and its series:name: index row.
		"DeleteSeries":           {bookres.Series},
		"ModifyBookAuthors":      {bookres.Authors},
		"SetBookAuthors":         {bookres.Authors},
		"RenameAuthorJournaled":  {bookres.Authors, bookres.Operations},
		"ResolveTombstoneChains": {bookres.Authors},
		// InvalidateAuthorsCache drops an in-memory cache and writes nothing; the
		// tombstone chain pass that calls it declares authors through
		// ResolveTombstoneChains.
		"InvalidateAuthorsCache": {},
		// DeleteSeriesIfUnreferenced is the same delete as DeleteSeries (series:<id>
		// and its series:name: index row) behind a count of the book rows that name
		// the series, taken under every book write lock. It takes those locks and
		// writes no book row: the books resource is not in its row.
		"DeleteSeriesIfUnreferenced": {bookres.Series},
		// --- book_file rows -----------------------------------------------------
		"CreateBookFile": fileRow,
		"UpdateBookFile": fileRow,
		// BatchUpsertBookFiles stages each row's book_files write and invalidates
		// the aggregates of the books it touches (batchUpsertBookFilesStaged), so it
		// is the whole file-row write, like UpdateBookFile.
		"BatchUpsertBookFiles":    fileRow,
		"UpdateBookFiles":         fileRow,
		"ModifyBookFile":          fileRow,
		"ModifyBookFileNewAudio":  fileRow,
		"SetBookFileHash":         fileRow,
		"MoveBookFilesToBook":     fileRow,
		"MoveBookFilesToBookBulk": fileRow,
		"DeleteBookFilesByIDs":    Union(fileRow, []bookres.Resource{bookres.FingerprintIndex}),
		"BatchCreateBookFiles":    fileRow,
		// UpdateBookFileHashes rewrites the bf row and its book_file_hash: index and,
		// when a hash changed, defers notifyBookFileChange (pebble_store_bookfiles.go),
		// which recomputes the books aggregate through ModifyBook: a file-row method.
		"UpdateBookFileHashes": fileRow,
		// A scan skip says which files on disk have no row on purpose.
		"AddScanSkips":    {bookres.BookFiles},
		"RemoveScanSkips": {bookres.BookFiles},
		// The intro and timeout methods leave the books aggregate to the caller.
		"ClearBookFileIntro": {bookres.BookFiles},
		"ClearIntroTimeouts": {bookres.BookFiles},
		"RecordIntroTimeout": {bookres.BookFiles},
		"SetBookFileIntro":   {bookres.BookFiles},
		// ReparseBookFileIntro rewrites the intro parse of one bf row under the row's
		// lock (writeIntroRow, as SetBookFileIntro) and mirrors it into memdb.
		"ReparseBookFileIntro":                {bookres.BookFiles},
		"ModifyBookFileDeferAggregates":       {bookres.BookFiles},
		"ModifyBookFileReportingRecompute":    fileRow,
		"CarryOverFingerprintWindows":         {bookres.FingerprintIndex},
		"DeleteOrphanBookFileAcoustIDEntries": {bookres.BookFiles},
		// RetireAuthorBooksLegacy deletes the author_books_legacy: rows (F5-18j),
		// which the store-key vocabulary files under authors; it writes no book
		// or credit row.
		"RetireAuthorBooksLegacy": {bookres.Authors},
		// --- files on disk -------------------------------------------------------
		"Reflink":                  {bookres.Files},
		"RemoveClonePath":          {bookres.Files},
		"CleanupOrphanedTempFiles": {bookres.Activity, bookres.Files},
		"CleanupStaleTempFiles":    {bookres.Files},
		"RemoveOldBackupFiles":     {bookres.Files},
		// --- external ids, user state, sync ids ---------------------------------
		"ReassignExternalID": {bookres.ExternalIDs},
		// ReassignExternalIDs (plural) moves every ext_id: row of one book to
		// another: the primary rows and both reverse-key families.
		"ReassignExternalIDs":      {bookres.ExternalIDs},
		"BackfillExternalIDs":      {bookres.ExternalIDs, bookres.Settings},
		"SetUserPreferenceForUser": {bookres.UserState},
		"SetRaw/user_state":        {bookres.UserState},
		"DeleteRaw":                {bookres.UserState},
		// AddBookUserTag writes user_tag:book:<id> only (SetBookUserTags) and asks
		// the search index to reindex; CreateBookmark writes bookmark: rows.
		"AddBookUserTag":       {bookres.UserState},
		"CreateBookmark":       {bookres.UserState},
		"SetUserBookState":     {bookres.UserState},
		"SetUserPosition":      {bookres.UserState},
		"SetUserPositionAt":    {bookres.UserState},
		"ClearUserPositions":   {bookres.UserState},
		"CopyBookmarkIfAbsent": {bookres.UserState},
		"MintOrGetSyncID":      {bookres.SyncIdentity},
		"RecordSyncMerge":      {bookres.SyncIdentity},
		// The sync-file rows (sync_file:<id>, sync_file:lookup:, sync_file:book:).
		"MintOrGetSyncFileID":   {bookres.SyncIdentity},
		"ClearSyncRedirect":     {bookres.SyncIdentity},
		"RepointSyncFileToBook": {bookres.SyncIdentity},
		"RepointSyncFile":       {bookres.SyncIdentity},
		// --- undo journal, review items, journals, stores of one resource ----------
		"RecordOperationChange": {bookres.Operations},
		// RecordMetadataChange writes one metadata_change:<book>:<field>:<ns> row
		// (pebble_store_metadata.go): the history of a book lives on the book's own
		// key space, so books, as RecordPathChange does. It writes no book row.
		"RecordMetadataChange": {bookres.Books},
		// RecordPathChange writes one path_history:<book>:<ts> row
		// (pebble_store_scancache.go): the move ledger of a book, on the book's own
		// key space. It writes no book row.
		"RecordPathChange": {bookres.Books},
		// The v1 operation rows: op_result:<op>:<book>, operation:<id> and operationlog:<id>:*.
		"DeleteOperationWithLogs":       {bookres.Operations},
		"CreateOperationChange":         {bookres.Operations},
		"JournalStep":                   {bookres.Operations},
		"MarkOperationChangesReverted":  {bookres.Operations},
		"RebuildOpChangeByBookIndex":    {bookres.Operations},
		"EnsureOpChangeByBookIndexWith": {bookres.Operations},
		"UpsertReviewItem":              {bookres.ReviewItems},
		"DeleteReviewItemIfPending":     {bookres.ReviewItems},
		"SubmitAuthorDedupJob":          {bookres.ReviewItems},
		// RebuildReviewStatusIndex deletes stale and writes missing
		// review_item:status:* rows in one batch (review_store.go); with apply
		// false it writes nothing, but the row is the method's widest call.
		"RebuildReviewStatusIndex": {bookres.ReviewItems},
		"DedupTriageApply":         {bookres.Embeddings},
		"AIJournalPruner":          {bookres.AIJournal},
		"OpenWhisperJournal":       {bookres.AIJournal},
		"RebuildIdentIndex":        {bookres.Indexes},
		"AppendFileEvent":          {bookres.FileProvenance},
		"SetFileProvExportCursor":  {bookres.FileProvenance},
		"SetRaw/authority_lists":   {bookres.AuthorityLists},
		"DeleteRawBatch":           {bookres.AuthorityLists},
		"SetRaw/cover_text":        {bookres.CoverText},
		// The merge package's raw keys are three families on one SetRaw/DeleteRaw
		// interface, so a caller names the family: the combine journal and its
		// undo-applied record (merge:combine-journal:, merge:combine-undo-applied:)
		// are the undo journal (operations); merge_user_state_pending: and
		// merge:survivor-reconcile: are listening state (SetRaw/user_state,
		// DeleteRaw/user_state); merge:group-redirect: is a book redirect (books). A
		// bare SetRaw has NO row on purpose: it means a different family on every
		// interface, and a caller that cannot say which gets no row. The bare
		// DeleteRaw row above is the user_state keys, which is what the converted
		// groups' interfaces delete; the jobs name the family they mean.
		"SetRaw/merge_journal":     {bookres.Operations},
		"SetRaw/group_redirect":    {bookres.Books},
		"DeleteRaw/user_state":     {bookres.UserState},
		"DeleteRaw/merge_journal":  {bookres.Operations},
		"DeleteRaw/group_redirect": {bookres.Books},
		// retention-and-hygiene's sweep of the dead book:series: and book:author:
		// indexes, which keyfamilies.go registers as children of the book: family.
		"DeleteRaw/dead_book_index": {bookres.Books},
		// The settings row and the metrics store.
		"SetSetting":          {bookres.Settings},
		"SweepExpiredMetrics": {bookres.Metrics},
		// MarkBookAggregatesBackfillDone writes system:backfill:book_aggregates_v1_done,
		// an index backfill marker the store maintains itself and the storediff map
		// excludes as no kind's resource: an explicit empty row.
		"MarkBookAggregatesBackfillDone": {},
		// The activity store.
		"ActivityFlushOp":              {bookres.Activity},
		"CompactActivityEntries":       {bookres.Activity},
		"MaintainActivityLog":          {bookres.Activity},
		"RecompactActivityDigests":     {bookres.Activity},
		"BackfillFilterIndexWindow":    {bookres.Activity},
		"MarkFilterIndexBackfillDone":  {bookres.Activity},
		"ClearFilterIndexBackfillDone": {bookres.Activity},
		"ReconcileFilterIndexCoverage": {bookres.Activity},
		// The run's own rows (opv2:row:) and the judged markers are op rows, not an
		// Effects resource: mapped, with no resource.
		"ReplaceOpRowsPrefix": {},
		"SaveClassLists":      {},
		"ClearClassLists":     {},
		// The pass index keys of the books group: by-book keys of one book row
		// (book_atpath, book_hash, the signature sidecar), all books.
		"RepairBookHashIndex":     {bookres.Books},
		"RebuildBookAtPathIndex":  {bookres.Books},
		"BackfillBookAtPathIndex": {bookres.Books},
		"MigrateBookSigToSidecar": {bookres.Books},
	}
	addComposites(rows)
	return rows
}

// addComposites adds the rows of the group-level writer methods whose
// chain is several base rows. Each is built from the base rows it reaches, so
// the chain is stated once and a widened base row widens the composite.
func addComposites(rows map[string][]bookres.Resource) {
	// The purge (audiobooks.PurgeSoftDeletedUnattended): the carry
	// (merge.CarryStateThenHardDelete(Locked)) and then store DeleteBook per book,
	// plus what the purge itself writes: the books row it retires, the external ids
	// it reroutes and the bytes it removes (files; the purge_pending_file: journal
	// that records a removal not yet carried out describes those bytes, so it is
	// filed under files too). It writes NO undo journal: CarryStateThenHardDelete
	// hands FollowAbsorbedJournaled a nil persist, and nothing in the purge records
	// an opchange: row, so `operations` is not declared (stack review n4). The carry
	// and the delete are one source with F5-10's rows: a purge excludes every kind
	// that writes what they write.
	rows["RunAutoPurgeSoftDeleted"] = Union(
		[]bookres.Resource{bookres.Books, bookres.ExternalIDs, bookres.Files},
		rows["CarryStateThenHardDelete"], rows["DeleteBook"])
	// Trash cleanup (versions.CleanupTrashedVersions) does NOT go through the
	// carry or DeleteBook: its store surface (versions.TrashedVersionCleaner) writes
	// version rows (UpdateBookVersion: books), the purge unlinks the version's files
	// (files), and the merge-stop streak counter is a raw key
	// (versions:trash_cleanup:merge_stop_streak) kept like a setting (settings).
	rows["CleanupTrashedVersions"] = Union([]bookres.Resource{bookres.Books, bookres.Files, bookres.Settings})
	// The author merge writers (internal/authormerge): DeleteAuthor and
	// MergeDeleteAuthor run the store's deleteAuthor, whose
	// repointPrimaryScalarsBeforeDelete calls ModifyBook on every book whose
	// primary author is the one deleted; MoveCredits writes through
	// ModifyBookCredits (or SetBookAuthors plus ModifyBook) and journals the move.
	rows["DeleteAuthor"] = Union([]bookres.Resource{bookres.Authors}, rows["ModifyBook"])
	rows["MergeDeleteAuthor"] = Union([]bookres.Resource{bookres.Authors, bookres.Operations}, rows["ModifyBook"])
	rows["MoveCredits"] = Union([]bookres.Resource{bookres.Operations}, rows["ModifyBookCredits"], rows["SetBookAuthors"])
	// RunBulkWriteBack (server.runBulkWriteBack, delegated through
	// maintenance.Deps) is one opaque pass per book: the rename step moves the
	// files (files) and repoints their rows through the book write (the
	// ModifyBook and UpdateBookFile rows), the tag write stamps the provenance
	// ledger (file_provenance), the batch is logged (activity), the resume
	// checkpoint is an operation-state row (operations) and a failed or healed
	// rename records or clears its rename_path_write_failure: preference key
	// (user_state, as repoint-unrecorded-renames' SetUserPreferenceForUser row).
	rows["RunBulkWriteBack"] = Union(
		[]bookres.Resource{bookres.Files, bookres.FileProvenance, bookres.Activity, bookres.Operations, bookres.UserState},
		rows["ModifyBook"], rows["UpdateBookFile"])
	// The user-merge service's three writes (internal/usermerge) move one account
	// into another, in families: listening state and preferences (ubs:, upos:,
	// idx:ubs:status:, pref:, bookmarks and playlists: user_state, the F5-10
	// playlists ruling), collections the account created (collections), API keys,
	// OAuth identities and invites with their apikey:/oauthid: owner-index rows
	// (auth_credentials), the merged-away account's sessions, which it revokes
	// (auth_sessions), the retire step on the account rows (users) and the merge
	// journal that records every step (operations).
	userMerge := []bookres.Resource{bookres.UserState, bookres.Collections, bookres.AuthCredentials,
		bookres.AuthSessions, bookres.Users, bookres.Operations}
	rows["ApplyUserMerge"] = userMerge
	rows["ResumeUserMerge"] = userMerge
	rows["UndoUserMerge"] = userMerge
	// F5-07's boot-time writers.
	rows["StripMovementAtoms"] = Union(
		[]bookres.Resource{bookres.Files, bookres.Settings, bookres.FileProvenance}, rows["UpdateBookFile"])
	rows["RemuxMalformedM4BFiles"] = Union([]bookres.Resource{bookres.Files, bookres.Settings}, rows["UpdateBookFile"])
	rows["TranscodeMalformedM4BFiles"] = Union([]bookres.Resource{bookres.Files, bookres.Settings}, rows["UpdateBookFile"])
	// QuarantineBook renames the files into .failed/ (files), repoints each
	// book_file row through UpdateBookFile, records the move with RecordPathChange
	// (path history lives on the book's key space: books) and calls ModifyBook;
	// then the done flag (settings).
	rows["QuarantineKnownBadFiles"] = Union(
		[]bookres.Resource{bookres.Files, bookres.Settings, bookres.Books}, rows["UpdateBookFile"], rows["ModifyBook"])
}
