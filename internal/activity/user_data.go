// file: internal/activity/user_data.go
// version: 1.9.3
// guid: 8f75db40-9f7a-4cb3-ad7f-757dd64ea827
// last-edited: 2026-11-09

package activity

import (
	"encoding/json"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TypeTrashDiscardProgressPurge is the audit entry
// audiobooks.DiscardProgressAndPurge records when the owner drops every
// user's listening state on a book in the trash and purges it.
const TypeTrashDiscardProgressPurge = "trash_discard_progress_purge"

// TypeTrashForgetPendingFileRecords is the audit entry
// audiobooks.ForgetWaitingFileRecords records when the owner drops the journal
// records of file removals that were waiting for a folder no pass could decide.
// It names how many records and paths; no file and no book was touched.
const TypeTrashForgetPendingFileRecords = "trash_forget_pending_file_records"

// DetailProgressSummary is the Details key of a TypeTrashDiscardProgressPurge
// entry that holds the discarded state: one line per user, with the user's
// name and progress ("reader: 42%, at 1:02:03").
const DetailProgressSummary = "progress_summary"

// The audit-tier entry types that name another account or an administrator by
// name. TypesNamingAccounts is the deny-list NamesOthersUserData holds them to;
// the writers record them under these constants so a renamed type cannot drift
// out of it.
const (
	// TypeAuthEmailDisplaced: a verified sign-in or an accepted invitation took
	// an email back from unverified accounts (summary and details name the new
	// and the displaced account ids).
	TypeAuthEmailDisplaced = "auth_email_displaced"
	// TypeGuestServiceTokenPrefix starts the six guest-token audit types
	// (minted, mint_failed, revoked, revoke_failed, and the admin-issued
	// reissued and reissue_failed): each names the guest's account id and the
	// Cloudflare token id (reissue entries also the previous one), and the
	// failures carry the Cloudflare error text. NamesOthersUserData matches the
	// prefix, so a new type under it is withheld without a change here.
	TypeGuestServiceTokenPrefix = "guest_service_token_"
	// TypeUserMerge: an admin merged one account into another (or undid it).
	TypeUserMerge = "user_merge"
	// TypeAdminDebugEdit and TypeAdminDebugUndo: an admin edited or undid an
	// edit of a book or book file; Details["actor"] is "username (ULID)".
	TypeAdminDebugEdit = "admin_debug_edit"
	TypeAdminDebugUndo = "admin_debug_undo"
)

// DetailActor is the Details key of the audit entries that name the person who
// acted ("username (ULID)"): the trash discard-and-purge, the trash's forget of
// waiting purge file records, and the admin debug edit and undo. The actor is
// the owner or an admin, but the username is still an account fact the
// library.view activity routes do not serve.
const DetailActor = "actor"

// userDataDetails names, per entry type, the Details keys that carry other
// users' own data (listening state and positions) or an account's name. The
// activity log routes are library.view reads; WithoutOthersUserData removes
// these keys for a caller who may not manage users, as the trash listing
// narrows the same summary (audiobooks.TrashProgressInfo.ForViewer). The rows
// themselves are about a book and stay visible.
var userDataDetails = map[string][]string{
	TypeTrashDiscardProgressPurge: {DetailProgressSummary, DetailActor},
	// The forget of waiting purge file records names its actor next to the
	// paths it dropped; the paths and counts are about files and stay.
	TypeTrashForgetPendingFileRecords: {DetailActor},
	TypeAdminDebugEdit:                {DetailActor},
	TypeAdminDebugUndo:                {DetailActor},
}

// typeNamesAccounts reports whether an entry of type t is an account or
// identity event: its summary or details carry account ids and, for some,
// provider error text, so the whole row is withheld from a caller who may not
// manage users. It is by type, not by wording: "account <id>" is not a pattern
// userTextPattern can safely own.
func typeNamesAccounts(t string) bool {
	switch t {
	case TypeAuthEmailDisplaced, TypeUserMerge:
		return true
	}
	return strings.HasPrefix(t, TypeGuestServiceTokenPrefix)
}

// WithoutOthersUserData returns e without the Details that carry other users'
// own data, for a caller who may not manage users: the per-type keys
// (userDataDetails) and, for every entry, any detail whose key names a user or
// whose text does (withoutUserAttrs), at any depth. The activity store keeps the
// attributes of a log line as Details (the Writer copies every slog attribute,
// reporter.Log mirrors every attribute of an operation log line), so a row with
// a clean summary and a "user_id", "email" or "owner" detail is served as the
// same line is on the operation log routes (WithoutUserAttrs): without it. e is
// not modified: a Details map that loses a key is copied first.
func WithoutOthersUserData(e database.ActivityEntry) database.ActivityEntry {
	if len(e.Details) == 0 {
		return e
	}
	details := e.Details
	if keys := userDataDetails[e.Type]; len(keys) > 0 {
		for _, k := range keys {
			if _, ok := details[k]; !ok {
				continue
			}
			if len(details) == len(e.Details) {
				details = maps.Clone(details)
			}
			delete(details, k)
		}
	}
	e.Details = withoutUserAttrs(details)
	return e
}

// TagUserData is the tag Writer puts on a server log line that names a user or
// carries one user's own data (NamesUserText). It is written with the row, so a
// row that has it stays withheld from a caller who may not manage users
// whatever its source or wording; NamesOthersUserData also recognises the same
// lines by their text, which is what covers rows stored before the tag existed.
const TagUserData = "user-data"

// userAttrKeyParts are the fragments of a log key that name a user or an
// account: "user_id", "username", "target_user_id", "email", "owner_email",
// "account", "actor", "listener", "login", and the user-merge param names
// "survivor_id" and "absorbed_id". A key is matched case-insensitively on any of
// them, so a new "<something>_user" key is covered without being listed. One
// list serves both readings of a log line: the attributes of a line
// (userAttrKey, WithoutUserAttrs) and the text the Writer renders from them
// (userTextPattern's id-bearing alternative), so the two cannot drift apart.
// "uid" is a token, not a fragment ("guid" holds it); see userAttrKey.
var userAttrKeyParts = []string{"user", "email", "account", "actor", "owner", "listener", "login", "survivor", "absorbed"}

// userKeyRegexp is a regexp source for one key that names a user: a word that
// holds a userAttrKeyParts fragment, or "admin" (a sentence says "first admin
// <id>"; an attribute named for an admin is not dropped on that word alone), or
// the token uid or uids.
var userKeyRegexp = func() string {
	words := append([]string{"admin"}, userAttrKeyParts...)
	parts := make([]string, len(words))
	for i, p := range words {
		parts[i] = regexp.QuoteMeta(p)
	}
	return "(?:[a-z0-9_]*(?:" + strings.Join(parts, "|") + ")[a-z0-9_]*|uids?)"
}()

// userTextPattern finds the ways a log line names a user:
//
//   - a key=value or key: pair whose key is a user, account or e-mail field
//     (user=, user_id=, username=, owner_user_id=, adminUser=, access_email=,
//     email=);
//   - a sentence that says "user <id>" where the id is id-shaped (it holds a
//     digit, a hyphen or an underscore, so "user should" and "user interface"
//     do not match). The abs progress handler logs "user=<id> ...
//     currentTime=...", the merge undo warns "user <id> progress on ...", and
//     the owner guard logs "user=... access_email=...";
//   - a key that names a user (userAttrKeyParts, or uid) followed by a
//     ULID-shaped id, after anything a log writes between a key and its value
//     ("(s)", a quote, "=", ":", a bracket, a parenthesis, spaces): "account
//     <id>", "account(s) [<id> <id>]", `owner "<id>"`, "first admin <id>",
//     "more than one user (<id>, <id>)", "owner=<id>", "account_id=<id>",
//     "account: <id>", "actor=<id>", "uid=<id>", "user_ids=[<id>]",
//     "users=[<id>]", "survivor_id=<id>", and a JSON-encoded pair
//     `"target_user_id":"<id>"`, whose quote sits between the key and the colon;
//   - the phrase "user listening state" (a store that cannot restore it names
//     the user and the book after it);
//   - an e-mail address.
//
// It is a deny-list on purpose: it errs towards withholding a line, and a
// line that names a user with none of these shapes passes (whole subsystems
// that write such lines are held back by their name instead:
// userDataSubsystems).
var userTextPattern = regexp.MustCompile(
	`(?i)(?:^|[^a-z0-9])(?:(?:owner_|admin_?)?user(?:_?id|_?name)?|access_?email|e-?mail)\s*[=:]` +
		`|(?:^|[^a-z0-9])user\s+[0-9a-z_-]*[0-9_-][0-9a-z_-]*` +
		`|(?:^|[^a-z0-9])` + userKeyRegexp + `(?:\(s\))?["']?\s*[=:\[("']*\s*["'\[(]*(?-i:[0-9A-Z]{20,})` +
		`|(?:^|[^a-z0-9])user\s+listening\s+state` +
		`|[a-z0-9._%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}`)

// NamesUserText reports whether s, a log line or an entry summary, names a user
// (userTextPattern).
//
// It runs once per stored entry for every activity read by a caller without
// users.manage (NamesOthersUserData is the store's ExcludeEntry), and the
// pattern runs on Go's backtracker: on 2026-11-30 it was 74% of the CPU of GET
// /api/v1/activity/sources, about 13.8 s for one call on an idle 10-core host
// late in the reach oracle's pass. So a line that cannot match is answered
// without the pattern (mayNameUser), which is exact: it changes no answer.
func NamesUserText(s string) bool {
	return s != "" && mayNameUser(s) && userTextPattern.MatchString(s)
}

// userTextLiterals are substrings at least one of which every match of
// userTextPattern contains, compared in lower case: "user" (its key=value,
// "user <id>" and "user listening state" alternatives), "mail" (access_email,
// email, e-mail), "@" (an e-mail address), and every word userKeyRegexp
// accepts, which is "admin", "uid" and userAttrKeyParts. It is built from
// userAttrKeyParts, as userKeyRegexp is, so a key part added there is a literal
// here. A new alternative of userTextPattern must add its own literal here:
// TestMayNameUser_AgreesWithThePattern fails a pattern match this list misses.
var userTextLiterals = append([]string{"user", "mail", "@", "admin", "uid"}, userAttrKeyParts...)

// mayNameUser is false only when s cannot match userTextPattern: s is ASCII
// and holds none of userTextLiterals in any case. Input with a byte outside
// ASCII is always handed to the pattern, because its (?i) folds two non-ASCII
// letters onto ASCII ones (U+017F long s onto s, U+212A Kelvin sign onto k), so
// a lower-cased substring test could miss a line the pattern withholds, and
// this predicate fails closed.
func mayNameUser(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return true
		}
	}
	lower := strings.ToLower(s)
	for _, lit := range userTextLiterals {
		if strings.Contains(lower, lit) {
			return true
		}
	}
	return false
}

// WithheldUserText stands in for a free-text field (an operation's error, its
// progress message) that names another user, for a reader without users.manage.
// The field is replaced whole rather than scrubbed: the line is a sentence, not
// a record with a user-id cell, so a half-redacted sentence would still
// describe the account.
const WithheldUserText = "withheld: this text names a user"

// WithoutOthersUserText is s, or WithheldUserText when s names other users'
// own data (NamesOthersUserLog on the text with no source). An empty s stays
// empty. It is the field-level twin of the line filter, for an operation's
// error and progress message that its row serves to every library.view caller.
func WithoutOthersUserText(s string) string {
	if s != "" && NamesOthersUserLog("", s) {
		return WithheldUserText
	}
	return s
}

// userDataSubsystems are the logger subsystems (logger.New("<name>")) whose
// lines are about accounts or one user's listening state, so every line of
// theirs is withheld: the abs compatibility layer logs every user's progress,
// the merge service the progress it moved, the invite, OAuth and auth layers
// the accounts they create, displace and look up, and the playback store the
// (user, book) rows it reads and writes. A name ending in "-" or "." is a prefix
// ("abs-" covers "abs-cache", "abs." covers "abs.progress"). Names compare
// case-insensitively.
var userDataSubsystems = []string{
	"abs", "abs-", "abs.", "merge",
	"server.invites", "handlers.invites", "oauth.resolve",
	"database.auth", "database.playback",
}

// userDataSource reports whether a server log source or logger subsystem name
// writes lines about users (userDataSubsystems).
func userDataSource(src string) bool {
	src = strings.ToLower(src)
	for _, n := range userDataSubsystems {
		if src == n || ((strings.HasSuffix(n, "-") || strings.HasSuffix(n, ".")) && strings.HasPrefix(src, n)) {
			return true
		}
	}
	return false
}

// summarySubsystem returns the logger subsystem a server log summary starts
// with ("abs" for "abs: progress patch ..."), or "" when it has none.
//
// The writer cannot tell a subsystem from the line itself: the server installs
// slog's text handler as the default, so every logger.New line arrives as
// `msg="<subsystem>: <text>"`, which parses to Source "server" and keeps the
// subsystem only as the summary's prefix. (A line in the older "[info] abs:
// ..." layout carries it as the Source instead.)
func summarySubsystem(summary string) string {
	name, _, ok := strings.Cut(summary, ": ")
	if !ok || name == "" || strings.ContainsAny(name, " \t=\"") {
		return ""
	}
	return name
}

// NamesOthersUserLog reports whether one server log line, given as the logger
// subsystem it came from and its message, carries other users' own data: its
// source or the "<subsystem>: " prefix of its message is a user-data subsystem
// (userDataSource), or its text names a user (NamesUserText).
//
// It is the one predicate for a log line. The activity filter applies it to a
// "system" entry (NamesOthersUserData) and the diagnostics export applies it to
// a system_activity_logs row, so the two cannot disagree about which lines a
// caller without users.manage may read.
func NamesOthersUserLog(source, message string) bool {
	return namesUserDataSubsystem(source, message) || NamesUserText(message)
}

// namesUserDataSubsystem is NamesOthersUserLog without the text test: the line's
// source, or the "<subsystem>: " its message starts with, is a user-data
// subsystem (userDataSource). NamesOthersUserData calls it for a "system" entry
// and applies NamesUserText to the summary once, for every type, rather than
// running the pattern twice on a system entry's summary.
func namesUserDataSubsystem(source, message string) bool {
	return userDataSource(source) || userDataSource(summarySubsystem(message))
}

// uidTokenPattern finds uid or uids as a whole token of a key, so "uid",
// "owner_uid" and "uids" match and "guid" does not.
var uidTokenPattern = regexp.MustCompile(`(?:^|[^a-z0-9])uids?(?:[^a-z0-9]|$)`)

// userAttrKey reports whether the log attribute key k names a user
// (userAttrKeyParts, or uid as a token).
func userAttrKey(k string) bool {
	k = strings.ToLower(k)
	for _, part := range userAttrKeyParts {
		if strings.Contains(k, part) {
			return true
		}
	}
	return uidTokenPattern.MatchString(k)
}

// countKeyPattern is the snake_case key shapes that name a count or a flag
// about users rather than a user: a suffix _count, _counts, _cleared, _total or
// _only, or a prefix num_, n_ or count_ ("users_cleared", the trash purge's
// count of listening states it dropped; "user_count"; "owner_only"). A key has to
// match one of these for a number or boolean under it to stay. Matching is on the
// whole key after a lowercase, with the underscore required: "account" ends in
// "count" and a camelCase "userCount" is not allowlisted, so both fail closed.
var countKeyPattern = regexp.MustCompile(`(?:_(?:counts?|cleared|total|only)$)|(?:^(?:num|n|count)_)`)

// countOrFlag reports whether the value v under the user-naming key k is a count
// or a flag about users, not one of them, and so stays: a number or a boolean
// under a key of one of the allowlisted shapes (countKeyPattern). Anything else
// under a user-naming key goes, numbers included: an identifying number, such
// as a numeric user id, is not made harmless by being a number.
func countOrFlag(k string, v any) bool {
	switch v.(type) {
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return countKeyPattern.MatchString(strings.ToLower(k))
	}
	return false
}

// dropsUserAttr reports whether the map entry (k, v) is left out of a log
// line's attributes for a caller without users.manage: its key names a user
// (userAttrKey) and its value is not a count or a flag about users (countOrFlag).
// It is the one key rule: withoutUserAttrValue drops by it and NamesUserAttr
// answers by it, so the two cannot differ.
func dropsUserAttr(k string, v any) bool {
	return userAttrKey(k) && !countOrFlag(k, v)
}

// NamesUserAttr reports whether the log attribute (key, v) carries a user's own
// data, which is to say whether WithoutUserAttrs would remove or alter anything
// of it: its key names a user and its value is not a count or a flag
// (dropsUserAttr), or v is text that names a user (NamesOthersUserLog), or v is
// a map or list (Go values as json.Unmarshal builds them: map[string]any and
// []any) holding such an entry or text at any depth. A caller that decides
// whether to show a line at all, not just which attributes of it, uses this so
// it hides at least what WithoutUserAttrs would have redacted.
func NamesUserAttr(key string, v any) bool {
	if dropsUserAttr(key, v) {
		return true
	}
	cleaned, keep := withoutUserAttrValue(v)
	return !keep || !reflect.DeepEqual(cleaned, v)
}

// withoutUserAttrValue returns v with every attribute that names a user left
// out of the maps it holds, and keep=false when v itself is text that names a
// user (NamesUserText).
func withoutUserAttrValue(v any) (out any, keep bool) {
	switch t := v.(type) {
	case string:
		return t, !NamesOthersUserLog("", t)
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			if dropsUserAttr(k, e) {
				continue
			}
			if cleaned, ok := withoutUserAttrValue(e); ok {
				m[k] = cleaned
			}
		}
		return m, true
	case []any:
		list := make([]any, 0, len(t))
		for _, e := range t {
			if cleaned, ok := withoutUserAttrValue(e); ok {
				list = append(list, cleaned)
			}
		}
		return list, true
	}
	return v, true
}

// withoutUserAttrs returns a copy of attrs without what names a user: every
// entry whose key names one (userAttrKey) and every value whose text does
// (NamesOthersUserLog), at any depth. attrs is not modified.
func withoutUserAttrs(attrs map[string]any) map[string]any {
	cleaned, _ := withoutUserAttrValue(attrs)
	return cleaned.(map[string]any)
}

// WithoutUserAttrs returns raw, the JSON attributes of one operation log line
// ("{}" when there are none), without what names a user: every attribute whose
// key names one (userAttrKey) and every value whose text does (NamesUserText),
// at any depth. A line's message can be clean while "user_id", "username" or
// "email" ride along as attributes, so a caller who may not read other users'
// data (users.manage) is served the line through this. Attributes that are not
// a JSON object are kept only when their text names no user.
func WithoutUserAttrs(raw string) string {
	if raw == "" || raw == "{}" {
		return raw
	}
	var attrs map[string]any
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
		if NamesOthersUserLog("", raw) {
			return "{}"
		}
		return raw
	}
	b, err := json.Marshal(withoutUserAttrs(attrs))
	if err != nil {
		return "{}"
	}
	return string(b)
}

// NamesOthersUserData reports whether entry e carries other users' own data, so
// only a caller who may manage users reads it (owner decision, 2026-10-24). The
// server's own log is mirrored into the activity log (Writer), and the abs
// progress handler, the merge service, the invite and auth layers and the owner
// guard write user ids, positions and e-mail addresses into it, which GET
// /activity serves at library.view; so an entry is withheld when it
//
//   - has the TagUserData tag (Writer stamped it), or
//   - is of an account or identity type (typeNamesAccounts): the email-
//     displacement, guest-token and user-merge audit rows, which name accounts
//     in their summary and details, or
//   - is a "system" entry of a user-data source or subsystem (userDataSource,
//     matched on its Source, on its source:<name> tag when a digest item has no
//     Source, and on the "<subsystem>: " prefix of its summary), or
//   - has a summary that names a user (NamesUserText), of any type: this is what
//     covers rows stored before the tag, and the engine's owner-apply line
//     ("owner apply by user <id>"), which is logged under its Repairs operation.
//
// It reads only the fields a store filter reads (never Details), so it can be
// the activity filter's ExcludeEntry predicate.
func NamesOthersUserData(e database.ActivityEntry) bool {
	if slices.Contains(e.Tags, TagUserData) {
		return true
	}
	if typeNamesAccounts(e.Type) {
		return true
	}
	if e.Type == "system" {
		// NamesOthersUserLog(e.Source, e.Summary), its text half left to the
		// NamesUserText below.
		if namesUserDataSubsystem(e.Source, e.Summary) {
			return true
		}
		for _, t := range e.Tags {
			if src, ok := strings.CutPrefix(t, "source:"); ok && userDataSource(src) {
				return true
			}
		}
	}
	return NamesUserText(e.Summary)
}
