// file: internal/server/wire_library_routes.go
// guid: b2c3d4e5-f6a7-8901-bcde-f23456789012

package server

import (
	"net/http"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
)

// wireLibraryRoutes registers cache, activity, split-book, filesystem, organize,
// metadata-cache, reading, playlists, user-management, version-groups, and
// admin-only routes on the protected group.
func (s *Server) wireLibraryRoutes(
	protected *gin.RouterGroup,
	cacheH *handlers.CacheHandler,
	activityH *handlers.ActivityHandler,
	activityCompactH *handlers.ActivityCompactHandler,
	splitBookH *handlers.SplitBookHandler,
	filesystemH *handlers.FilesystemHandler,
	importFolderH *handlers.ImportFolderHandler,
	organizeH *handlers.OrganizeHandler,
	metaCacheH *handlers.MetadataCacheHandler,
	readingH *handlers.ReadingHandler,
	playlistH *handlers.PlaylistHandler,
	collectionH *handlers.CollectionHandler,
	userH *handlers.UserHandler,
	versionsH *handlers.VersionsHandler,
) {
	protected.GET("/library/pending", s.perm(auth.PermLibraryView), s.listPendingFolders)
	protected.GET("/library/held", s.perm(auth.PermLibraryView), s.listHeldImports)
	protected.POST("/library/held/:id/dismiss", s.perm(auth.PermScanTrigger), s.dismissHeldImport)
	protected.POST("/library/pending/:id/retry", s.perm(auth.PermScanTrigger), s.retryPendingFolder)
	// Cache stats (operational metrics — auth-gated per SEC-7)
	protected.GET("/cache/stats", s.perm(auth.PermLibraryView), cacheH.HandleCacheStats)
	protected.GET("/cache/stats/history", s.perm(auth.PermLibraryView), cacheH.HandleCacheStatsHistory)

	// Activity log
	protected.GET("/activity", s.perm(auth.PermLibraryView), activityH.ListActivity)
	protected.GET("/activity/sources", s.perm(auth.PermLibraryView), activityH.ListActivitySources)
	protected.POST("/activity/compact", s.perm(auth.PermSettingsManage), activityCompactH.CompactActivity)
	// POST /activity/clamp-summaries (the retroactive summary clamp plus
	// vacuum) had no caller in the repo and no replacement (01-P81g). It
	// answers 410 Gone for one release (owner decision D9) and is then
	// removed. The settings.manage guard still runs first, so an
	// unauthenticated caller gets 401, a caller without the permission 403,
	// and only an allowed caller learns it is gone.
	protected.POST("/activity/clamp-summaries", s.perm(auth.PermSettingsManage), gone(""))
	protected.GET("/operations/:id/activity", s.perm(auth.PermLibraryView), activityH.ListOperationActivity)
	// A read, despite the verb: the body carries a group's member ids, which can
	// be several hundred ULIDs. Gated like the GET above.
	protected.POST("/operations/activity/merged", s.perm(auth.PermLibraryView), activityH.ListMergedOperationActivity)

	// Split-book dedup
	protected.POST("/dedup/split-book-scan", s.perm(auth.PermScanTrigger), splitBookH.TriggerSplitBookScan)
	protected.GET("/dedup/split-book-candidates", s.perm(auth.PermLibraryView), splitBookH.ListSplitBookCandidates)
	protected.POST("/dedup/split-book-candidates/:id/merge", s.perm(auth.PermLibraryEditMetadata), splitBookH.MergeSplitBookCandidate)
	protected.POST("/dedup/split-book-candidates/bulk-merge", s.perm(auth.PermLibraryEditMetadata), splitBookH.BulkMergeSplitBookCandidates)

	// Filesystem + import paths
	// The directory picker is core's GET /api/core/v1/library/browse
	// (rbac.OperatorRequirement()); HEAD's /filesystem/browse and
	// /filesystem/home are deleted with fileops' browse service (F7-09, R20).
	protected.POST("/filesystem/exclude", s.perm(auth.PermSettingsManage), filesystemH.CreateExclusion)
	protected.DELETE("/filesystem/exclude", s.perm(auth.PermSettingsManage), filesystemH.RemoveExclusion)
	protected.GET("/import-paths", s.perm(auth.PermSettingsManage), filesystemH.ListImportPaths)
	s.credRoute(protected, http.MethodPost, "/import-paths", s.perm(auth.PermSettingsManage), filesystemH.AddImportPath)
	protected.DELETE("/import-paths/:id", s.perm(auth.PermSettingsManage), filesystemH.RemoveImportPath)
	protected.POST("/import/file", s.perm(auth.PermScanTrigger), filesystemH.ImportFile)
	// One folder of chapter files as ONE book (scan.trigger, as /import/file).
	// Also in legacy_manifest.go, which the identity build serves from.
	protected.POST("/import/folder", s.perm(auth.PermScanTrigger), importFolderH.ImportFolder)

	// Organize
	protected.GET("/audiobooks/:id/preview-organize", s.perm(auth.PermLibraryOrganize), organizeH.PreviewOrganize)
	protected.POST("/audiobooks/:id/organize", s.perm(auth.PermLibraryOrganize), organizeH.OrganizeBook)

	// Metadata cache
	protected.GET("/audiobooks/metadata/cached", s.perm(auth.PermLibraryView), metaCacheH.ListCachedCandidates)
	protected.GET("/audiobooks/metadata/cache/review", s.perm(auth.PermLibraryView), metaCacheH.GetCacheReviewResults)
	protected.POST("/audiobooks/metadata/cache/review/selection", s.perm(auth.PermLibraryView), metaCacheH.ReviewSelectionCheck)
	protected.POST("/audiobooks/metadata/batch-apply-cached", s.perm(auth.PermLibraryEditMetadata), metaCacheH.BatchApplyFromCache)
	protected.POST("/audiobooks/:id/clear-no-match", s.perm(auth.PermLibraryEditMetadata), metaCacheH.ClearMetadataNoMatch)

	// Reading progress. Canonical noun is /audiobooks/, matching every other
	// per-book route; /books/:id/... is kept registered as a DEPRECATED alias
	// to the same handlers so existing callers keep working (naming-audit
	// 2026-09-25, class 1: docs/audits/2026-09-25-interface-naming-consistency.md).
	protected.POST("/audiobooks/:id/position", readingH.SetPosition)
	protected.GET("/audiobooks/:id/position", readingH.GetPosition)
	protected.GET("/audiobooks/:id/state", readingH.GetBookState)
	protected.PATCH("/audiobooks/:id/status", readingH.SetBookStatus)
	protected.DELETE("/audiobooks/:id/status", readingH.ClearBookStatus)
	protected.POST("/audiobooks/:id/status/repair", readingH.RepairBookStatus)
	protected.GET("/audiobooks/:id/rating", s.perm(auth.PermLibraryView), readingH.GetRating)
	protected.PATCH("/audiobooks/:id/rating", s.perm(auth.PermLibraryView), readingH.SetRating)
	// Deprecated aliases — DO NOT remove without a deprecation window; kept
	// for backward compatibility per naming-audit class 1.
	protected.POST("/books/:id/position", readingH.SetPosition)
	protected.GET("/books/:id/position", readingH.GetPosition)
	protected.GET("/books/:id/state", readingH.GetBookState)
	protected.PATCH("/books/:id/status", readingH.SetBookStatus)
	protected.DELETE("/books/:id/status", readingH.ClearBookStatus)
	protected.POST("/books/:id/status/repair", readingH.RepairBookStatus)
	protected.GET("/me/:status", readingH.ListByStatus)
	historyH := s.newReadingHistoryHandler()
	protected.GET("/me/reading-history", s.perm(auth.PermLibraryView), historyH.Get)
	protected.GET("/me/reading-stats", s.perm(auth.PermLibraryView), historyH.Stats)

	// Playlists
	protected.GET("/playlists", s.perm(auth.PermLibraryView), playlistH.ListPlaylists)
	protected.POST("/playlists", s.perm(auth.PermPlaylistsCreate), playlistH.CreatePlaylist)
	protected.GET("/playlists/:id", s.perm(auth.PermLibraryView), playlistH.GetPlaylist)
	protected.PUT("/playlists/:id", s.perm(auth.PermPlaylistsCreate), playlistH.UpdatePlaylist)
	protected.DELETE("/playlists/:id", s.perm(auth.PermPlaylistsCreate), playlistH.DeletePlaylist)
	protected.POST("/playlists/:id/books", s.perm(auth.PermPlaylistsCreate), playlistH.AddBooksToPlaylist)
	protected.DELETE("/playlists/:id/books/:bookID", s.perm(auth.PermPlaylistsCreate), playlistH.RemoveBookFromPlaylist)
	protected.POST("/playlists/:id/reorder", s.perm(auth.PermPlaylistsCreate), playlistH.ReorderPlaylist)
	protected.POST("/playlists/:id/materialize", s.perm(auth.PermPlaylistsCreate), playlistH.MaterializePlaylist)
	// GET /playlists/:id/export.m3u had no caller in the repo or in AudioBooth
	// (01-P81c). It answers 410 Gone for one release (owner decision D9) and is
	// then removed. It stays on the protected group, so an unauthenticated
	// caller still gets 401 and only a signed-in caller learns it is gone.
	protected.GET("/playlists/:id/export.m3u", s.perm(auth.PermLibraryView), gone(""))

	// Collections. This is the ONLY surface that can create a dynamic
	// (query-backed) collection: Audiobookshelf has no such concept, so its
	// create payload has nowhere to put a query and everything made through the
	// ABS routes is static.
	//
	// 🔴 EVERY WRITE IS GATED by collections.manage, not by the playlists'
	// playlists.create: collections are server-wide, so an
	// ungated write here would let any authenticated user rewrite what every
	// other user sees. The ABS surface enforces the same permission, and it has
	// to be both — anyone locked out on one surface could otherwise just call the
	// other.
	//
	// Reads are open to any authenticated caller by design: server-wide means
	// everyone sees them.
	//
	// The two /books routes add and remove members of a STATIC collection through
	// the store's locked operations (D77); a dynamic collection answers 409. They
	// carry the same gate as every other write here.
	protected.GET("/collections", s.perm(auth.PermLibraryView), collectionH.ListCollections)
	protected.GET("/collections/:id", s.perm(auth.PermLibraryView), collectionH.GetCollection)
	protected.POST("/collections", s.perm(auth.PermCollectionsManage), collectionH.CreateCollection)
	protected.PUT("/collections/:id", s.perm(auth.PermCollectionsManage), collectionH.UpdateCollection)
	protected.DELETE("/collections/:id", s.perm(auth.PermCollectionsManage), collectionH.DeleteCollection)
	protected.POST("/collections/:id/materialize", s.perm(auth.PermCollectionsManage), collectionH.MaterializeCollection)
	protected.POST("/collections/:id/books", s.perm(auth.PermCollectionsManage), collectionH.AddBooksToCollection)
	protected.DELETE("/collections/:id/books/:bookId", s.perm(auth.PermCollectionsManage), collectionH.RemoveBookFromCollection)

	// User management
	users := protected.Group("/users")
	{
		users.GET("", s.perm("users.manage"), userH.ListUsers)
		// s.credRoute: no API key may invite (create) a user. See
		// docs/plans/2026-10-07-apikey-expiry-and-privilege.md.
		s.credRoute(users, http.MethodPost, "/invite", s.perm("users.manage"), userH.CreateInvite)
		// The list never carries a token to an API key, and an emailed
		// invite's token only to an active admin (UserHandler
		// inviteTokenVisible): the token accepts the invite. Revoke and
		// resend take the invite's non-secret ID.
		users.GET("/invites", s.perm("users.manage"), userH.ListInvites)
		users.DELETE("/invites/:id", s.perm("users.manage"), userH.DeleteInvite)
		// Emails the invitee again. A credential route because the email
		// carries the invite link, whose token accepts the invitation; the
		// address is the one stored on the invite, never one from the request.
		s.credRoute(users, http.MethodPost, "/invites/:id/resend", s.perm("users.manage"), userH.ResendInvite)
		// A user's status and password are core's to change (wireAuthRoutes).
		s.credRoute(users, http.MethodPost, "/:id/deactivate", s.perm("users.manage"), gone(coreDisableRoute))
		s.credRoute(users, http.MethodPost, "/:id/reactivate", s.perm("users.manage"), gone(coreEnableRoute))
		s.credRoute(users, http.MethodPost, "/:id/reset-password", s.perm("users.manage"), gone(coreResetRoute))
		// Sets or clears another user's email as verified, so SSO sign-ins
		// with it link to that account: an identity change, hence credRoute;
		// the handler also requires the acting user to hold the admin role.
		s.credRoute(users, http.MethodPut, "/:id/email", s.perm("users.manage"), userH.SetUserEmail)

		// Account merge (merge :id into :target). Reads are plain admin GETs;
		// every POST is a credential route (no API key or ABS token may move
		// another account's sign-ins) behind the owner gate, and the handler
		// also requires the admin role. Apply, resume and undo run as the
		// maintenance.user-merge operation and only with a grant these
		// handlers mint. Registered before /:id/... so "merges" is not an id.
		users.GET("/merges", s.perm("users.manage"), userH.ListUserMerges)
		s.ownerCredRoute(users, http.MethodPost, "/merges/:jid/resume", s.perm("users.manage"), userH.ResumeUserMerge)
		s.ownerCredRoute(users, http.MethodPost, "/merges/:jid/undo", s.perm("users.manage"), userH.UndoUserMerge)
		users.GET("/:id/footprint", s.perm("users.manage"), userH.UserFootprint)
		users.GET("/:id/reading-history", s.perm("users.manage"), historyH.GetForUser)
		s.ownerCredRoute(users, http.MethodPost, "/:id/merge-into/:target/preview", s.perm("users.manage"), userH.PreviewUserMerge)
		s.ownerCredRoute(users, http.MethodPost, "/:id/merge-into/:target/apply", s.perm("users.manage"), userH.ApplyUserMerge)
	}

	// Version groups
	protected.GET("/audiobooks/:id/versions", s.perm(auth.PermLibraryView), versionsH.ListAudiobookVersions)
	protected.POST("/audiobooks/:id/versions", s.perm(auth.PermLibraryEditMetadata), versionsH.LinkAudiobookVersion)
	protected.DELETE("/audiobooks/:id/versions", s.perm(auth.PermLibraryEditMetadata), versionsH.UnlinkAudiobookVersion)
	protected.PUT("/audiobooks/:id/set-primary", s.perm(auth.PermLibraryEditMetadata), versionsH.SetAudiobookPrimary)
	protected.POST("/audiobooks/:id/split-version", s.perm(auth.PermLibraryEditMetadata), versionsH.SplitVersion)
	protected.POST("/audiobooks/:id/split-to-books", s.perm(auth.PermLibraryEditMetadata), versionsH.SplitSegmentsToBooks)
	protected.POST("/audiobooks/:id/move-segments", s.perm(auth.PermLibraryEditMetadata), versionsH.MoveSegments)
	protected.GET("/version-groups/:id", s.perm(auth.PermLibraryView), versionsH.GetVersionGroup)

	// Admin-only Phase 2 routes. Each is classified (wire_admin_role.go): the
	// cache key listing only returns state, so it opens with authentication
	// off; everything else keeps RequireAdmin and answers 401 in that mode.
	s.adminRoute(protected, adminRouteReadOnly, http.MethodGet, "/cache/stats/keys", cacheH.HandleCacheKeysIntrospection)
	// POST /cache/invalidate (flush one or all in-memory caches) had no
	// caller in the repo and no replacement (01-P81g). It answers 410 Gone
	// for one release (owner decision D9) and is then removed. It stays
	// behind RequireAdmin, so an unauthenticated caller still gets 401, a
	// non-admin 403, and only an admin learns it is gone. It is a flush
	// verb, so it keeps the 401 with authentication off as well. Until a
	// registered op replaces it, flushing a stale cache takes a restart.
	s.adminRoute(protected, adminRouteAlwaysAuthenticated, http.MethodPost, "/cache/invalidate", gone(""))
	// POST /admin/recompact-digests only enqueued the
	// maintenance.recompact-activity-digests op, which core's start route
	// starts just as well as its native kind since the tasks flip (POST
	// /operations/v2 is gone with it), and it had no caller in the repo (01-P81g). It
	// answers 410 Gone for one release (owner decision D9) and is then
	// removed. It stays behind RequireAdmin, so an unauthenticated caller
	// still gets 401, a non-admin 403, and only an admin learns it is gone.
	s.adminRoute(protected, adminRouteAlwaysAuthenticated, http.MethodPost, "/admin/recompact-digests",
		gone("POST /api/core/v1/tasks/definitions/"+string(recompactActivityDigestsKind)+"/runs"))
	// Per-guest Cloudflare service tokens (guest_service_tokens.go,
	// guest_key_reissue.go). All four are credential routes, GET included: the
	// list names guests and their token ids and makes the server call
	// Cloudflare, and the plan reads the real books policy, so no API key (a
	// leaked or delegated one) may use them; the revoke ends one guest's
	// phone-app access, and the reissue revokes the old key and mints and
	// emails a new one (or a first one), so the plan, revoke and reissue also
	// need the owner once one is set (ownerGateWhenOwnerSet). So
	// even the two reads keep RequireAdmin and answer 401 with authentication
	// off: they are not introspection. The admin gate runs before the
	// credential guard.
	s.credRoute(s.adminGroup(protected, adminRouteAlwaysAuthenticated, http.MethodGet, "/admin/guest-service-tokens"),
		http.MethodGet, "/admin/guest-service-tokens", s.handleListGuestServiceTokens)
	s.ownerCredRoute(s.adminGroup(protected, adminRouteAlwaysAuthenticated, http.MethodGet, "/admin/guest-service-tokens/plan"),
		http.MethodGet, "/admin/guest-service-tokens/plan", s.handlePlanGuestServiceToken)
	s.ownerCredRoute(s.adminGroup(protected, adminRouteAlwaysAuthenticated, http.MethodPost, "/admin/guest-service-tokens/:userId/revoke"),
		http.MethodPost, "/admin/guest-service-tokens/:userId/revoke", s.handleRevokeGuestServiceToken)
	s.ownerCredRoute(s.adminGroup(protected, adminRouteAlwaysAuthenticated, http.MethodPost, "/admin/guest-service-tokens/:userId/reissue"),
		http.MethodPost, "/admin/guest-service-tokens/:userId/reissue", s.handleReissueGuestServiceToken)
}

// recompactActivityDigestsKind is the native kind the retired
// /admin/recompact-digests route's 410 names, read from kindrename rather than
// spelled again (the maintenance plugin declares it).
var recompactActivityDigestsKind = func() tasks.Kind {
	t, _ := kindrename.Lookup("maintenance.recompact-activity-digests")
	return t.Kind
}()
