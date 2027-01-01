// file: internal/books/configkeys/rename_unconvert.go
// guid: d042fa77-8702-4e8f-8fee-47d908a4ca77

package configkeys

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/config"
)

// The inverse of rename_convert.go: a canonical key's JSON turned back into
// HEAD's effective value, for the layer that writes a canonical key through to
// the blob HEAD's release still reads (F3-07 e2). Everything here is a pure
// function of its argument.
//
// An inverse is the other half of Convert only where Convert loses nothing.
// Where it does, the inverse is deliberate about the gap, and each case is
// pinned by TestUnconvert_LossyCases:
//   - A canonical value HEAD cannot hold (a fractional day, a cron schedule, a
//     mode HEAD has no name for) is refused with ErrNotRepresentable, never
//     rounded: a retention or schedule that silently differs from what the
//     operator wrote is worse than a refused write.
//   - A HEAD field the canonical value has no place for (on_startup, a full
//     scan's due-check interval, an interval-only entry's enabled) is not
//     written. The result of an entry converter is the fields the canonical
//     value determines, to be overlaid on HEAD's existing entry; the caller
//     keeps the rest.

// The messages of the inverse-only refusals; none carries a value.
const (
	errNotApplicableMessage    = "cutover: the converter has no inverse"
	errNotRepresentableMessage = "cutover: the canonical value cannot be held at HEAD"
	errUnknownConverterMessage = "cutover: no such converter"
)

// ErrNotApplicable is returned by Unconvert for a converter with nothing to
// give back: never-stored (the value is never stored) and oidc-fold (see
// UnfoldOIDC), the two Convert answers with ErrNotStaged. An unknown name
// wraps it too.
var ErrNotApplicable = errors.New(errNotApplicableMessage)

// ErrNotRepresentable wraps a canonical value that is well formed but that
// HEAD's field cannot hold. The error never carries the value.
var ErrNotRepresentable = errors.New(errNotRepresentableMessage)

// ErrClockSchedule is the ErrNotRepresentable of a schedule that runs at a time
// of day or by a cron line. Nothing is lost by it: core's scheduler runs the
// canonical value, and only HEAD's interval field stays at its default.
var ErrClockSchedule = fmt.Errorf("%w: HEAD schedules by interval only", ErrNotRepresentable)

// errUnknownConverter marks a name this package defines no converter for, so a
// test can tell "no inverse written" from "stages nothing".
var errUnknownConverter = errors.New(errUnknownConverterMessage)

// HEAD's keep-forever log retention (core/log LogRetentionKeepForever): HEAD
// reads a stored 0 as the 90-day default, so canonical "keep forever" (0) is -1
// there.
const headLogRetentionKeepForever = -1

// Unconvert is Convert's inverse for t: the HEAD value of t's row that
// the canonical value in determines. A schedule's window is HEAD's own (its
// maintenance order), so a value in t's window, or in no window, is
// representable and one in another window is refused. The position in the window
// is not weighed: see decodeCanonSchedule.
func Unconvert(t Target, in json.RawMessage) (json.RawMessage, error) {
	if isScheduleConvert(t.Convert) {
		bad := func(what string) error { return fmt.Errorf("%w: %s: %s", ErrConvertInput, t.Convert, what) }
		unrep := func(what string) error { return fmt.Errorf("%w: %s: %s", ErrNotRepresentable, t.Convert, what) }
		return unconvertSchedule(t, in, bad, unrep)
	}
	return unconvert(t.Convert, in)
}

// Unconvert applies the inverse of converter name to in, a canonical key's
// JSON, and returns HEAD's value. The converters that stage nothing return
// ErrNotApplicable.
func unconvert(name string, in json.RawMessage) (json.RawMessage, error) {
	bad := func(what string) error { return fmt.Errorf("%w: %s: %s", ErrConvertInput, name, what) }
	unrep := func(what string) error { return fmt.Errorf("%w: %s: %s", ErrNotRepresentable, name, what) }
	switch name {
	case "":
		return in, nil
	case ConvertNeverStored, ConvertOIDCFold:
		return nil, fmt.Errorf("%w: %s", ErrNotApplicable, name)
	case ConvertAuthMode:
		var s string
		if err := json.Unmarshal(in, &s); err != nil {
			return nil, bad("want a string")
		}
		switch s {
		case "required":
			return json.RawMessage(`true`), nil
		case "disabled":
			return json.RawMessage(`false`), nil
		}
		return nil, unrep("HEAD has only on and off")
	case ConvertDaysToDuration:
		var d config.Duration
		if err := json.Unmarshal(in, &d); err != nil {
			return nil, bad("want a duration string")
		}
		days, ok := wholeUnits(d.Std(), hoursPerDay)
		if !ok {
			return nil, unrep("HEAD counts whole days")
		}
		return mustJSON(days), nil
	case ConvertMiBToBytes:
		n, err := number(in)
		if err != nil {
			return nil, bad("want a number of bytes")
		}
		if n != math.Trunc(n) || n < 0 || n > maxExactFloatInt {
			return nil, unrep("HEAD counts whole MiB")
		}
		if int64(n)%bytesPerMiB != 0 {
			return nil, unrep("HEAD counts whole MiB")
		}
		return mustJSON(int64(n) / bytesPerMiB), nil
	case ConvertLogRetention:
		n, err := number(in)
		if err != nil {
			return nil, bad("want a number of days")
		}
		if n != math.Trunc(n) || n < 0 {
			return nil, unrep("HEAD keeps a whole number of days, or -1 for ever")
		}
		if n == 0 {
			return mustJSON(headLogRetentionKeepForever), nil
		}
		return mustJSON(int64(n)), nil
	case ConvertUpdaterMode:
		var s string
		if err := json.Unmarshal(in, &s); err != nil {
			return nil, bad("want a string")
		}
		switch s {
		case "check":
			return json.RawMessage(`true`), nil
		case "off":
			return json.RawMessage(`false`), nil
		}
		return nil, unrep("HEAD has only on and off")
	case ConvertUpdaterChannel:
		var s string
		if err := json.Unmarshal(in, &s); err != nil {
			return nil, bad("want a string")
		}
		// Settings shows the release tracks under their own names (#5306), so
		// a chosen track reads back as itself. The two names bleeding-edge had
		// before the tracks, which a stored value may still hold, read as
		// bleeding-edge, the way the updater reads them (05-updater 5U.8).
		switch s {
		case "prerelease", "develop":
			s = "bleeding-edge"
		}
		return mustJSON(s), nil
	case ConvertUpdaterCheck:
		c, err := decodeCanonSchedule(Target{}, in, bad, unrep)
		if err != nil {
			return nil, err
		}
		if !c.Enabled {
			// HEAD reads any check_minutes at or below 0 as off.
			return mustJSON(0), nil
		}
		if c.Every == 0 {
			return nil, unrep("an enabled check needs an interval")
		}
		min, ok := wholeUnits(c.Every, minutesPerScheduleUnit)
		if !ok {
			return nil, unrep("HEAD counts whole minutes")
		}
		return mustJSON(min), nil
	case ConvertScheduleStandard, ConvertScheduleInterval, ConvertScheduleFullScan, ConvertScheduleZeroDaily, ConvertScheduleLibraryScan:
		return unconvertSchedule(Target{Convert: name}, in, bad, unrep)
	case ConvertCSVList:
		var list []string
		if err := json.Unmarshal(in, &list); err != nil {
			return nil, bad("want a list of strings")
		}
		return joinCSV(list, unrep)
	}
	return nil, fmt.Errorf("%w: %w: %w: %q", ErrNotApplicable, ErrConvertInput, errUnknownConverter, name)
}

// maxExactFloatInt is the largest integer a float64 holds exactly.
const maxExactFloatInt = 1 << 53

// wholeUnits is d in units when d is a whole, non-negative number of them.
func wholeUnits(d, unit time.Duration) (int64, bool) {
	if d < 0 || d%unit != 0 {
		return 0, false
	}
	return int64(d / unit), true
}

// joinCSV is the inverse of the csv-list split: items joined by a bare comma.
// An item that is empty once trimmed, or holds a comma, would not split back
// into itself, so it is refused.
func joinCSV(list []string, unrep func(string) error) (json.RawMessage, error) {
	items := make([]string, len(list))
	for i, item := range list {
		item = strings.TrimSpace(item)
		if item == "" || strings.Contains(item, ",") {
			return nil, unrep("an item is empty or holds a comma")
		}
		items[i] = item
	}
	return mustJSON(strings.Join(items, ",")), nil
}

// canonSchedule is a tasks.ScheduleConfig, which this package does not import.
// It must name every member of it: the decode is strict, and a member it does not
// know makes the config projection, and with it the server's start, fail on the
// first stored schedule that has one (TestUnconvert_ReadsEveryScheduleMember).
type canonSchedule struct {
	Enabled bool            `json:"enabled"`
	Every   config.Duration `json:"every"`
	DailyAt string          `json:"daily_at"`
	Cron    string          `json:"cron"`
	Window  string          `json:"window"`
	Order   int             `json:"order"`
	// Priority is core's alone: no HEAD entry has a field for it, so it is read
	// and left out, as a moved position is.
	Priority int `json:"priority"`
}

// scheduleIntent is what a canonical schedule says that HEAD can hold.
type scheduleIntent struct {
	Enabled bool
	Every   time.Duration // 0: none
}

// decodeCanonSchedule reads a ScheduleConfig and refuses what HEAD's entries
// cannot say: a time of day, a cron line, a window other than t's, a position
// with no window, and a negative interval.
//
// A position other than t's is accepted. No HEAD entry has a field for it, core's
// scheduler takes it from the canonical value, and a stored value keeps the
// position it was written with while t's moves whenever the maintenance order
// gains a member. Refusing it lost the entry's enabled and interval as well: a
// stored library_scan of 24h at position 19 read as the 6h default once
// the order had it at 20, and the error was logged on every settings change.
func decodeCanonSchedule(t Target, in json.RawMessage, bad, unrep func(string) error) (scheduleIntent, error) {
	var out scheduleIntent
	var c canonSchedule
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return out, bad("want a schedule object")
	}
	if c.DailyAt != "" || c.Cron != "" {
		return out, fmt.Errorf("%s: %w", t.Convert, ErrClockSchedule)
	}
	switch {
	case c.Window == "" && c.Order != 0:
		return out, unrep("a position with no window")
	case c.Window != "" && c.Window != t.Window:
		return out, unrep("HEAD's maintenance order fixes each task's window")
	}
	if c.Every.Std() < 0 {
		return out, unrep("a negative interval")
	}
	out.Enabled, out.Every = c.Enabled, c.Every.Std()
	return out, nil
}

// unconvertSchedule is the inverse of convertSchedule: the fields of HEAD's
// scheduled entry the canonical ScheduleConfig determines.
func unconvertSchedule(t Target, in json.RawMessage, bad, unrep func(string) error) (json.RawMessage, error) {
	name := t.Convert
	c, err := decodeCanonSchedule(t, in, bad, unrep)
	if err != nil {
		return nil, err
	}
	switch name {
	case ConvertScheduleInterval:
		// HEAD runs an interval-only task iff its interval is above 0 and never
		// reads Enabled: a disabled value must come back 0 whatever its interval.
		if !c.Enabled {
			return mustJSON(map[string]any{"interval": 0}), nil
		}
		if c.Every == 0 {
			return nil, unrep("an enabled entry needs an interval")
		}
		min, ok := wholeUnits(c.Every, minutesPerScheduleUnit)
		if !ok {
			return nil, unrep("HEAD counts whole minutes")
		}
		return mustJSON(map[string]any{"interval": min}), nil
	case ConvertScheduleLibraryScan:
		// The entry's enabled is its own row (periodic_enabled). A key turned
		// off has no timer, which HEAD says with interval 0; refusing it left
		// the default (every 6h) in HEAD's Config and logged an error on every
		// start.
		if !c.Enabled {
			return mustJSON(map[string]any{"interval": 0}), nil
		}
		min, ok := wholeUnits(c.Every, minutesPerScheduleUnit)
		if !ok {
			return nil, unrep("HEAD counts whole minutes")
		}
		return mustJSON(map[string]any{"interval": min}), nil
	case ConvertScheduleFullScan:
		hours, ok := wholeUnits(c.Every, hoursPerSchedulePeriod)
		if !ok {
			return nil, unrep("HEAD counts whole hours")
		}
		// The due-check interval has no canonical field: it is left out.
		return mustJSON(map[string]any{"enabled": c.Enabled, "period_hours": hours}), nil
	}
	min, ok := wholeUnits(c.Every, minutesPerScheduleUnit)
	if !ok {
		return nil, unrep("HEAD counts whole minutes")
	}
	// on_startup has no canonical field: it is left out.
	return mustJSON(map[string]any{"enabled": c.Enabled, "interval": min}), nil
}

// ---- the OIDC fold ----

// The HEAD names the fold reads.
const (
	oauthEnabled     = "oauth_enabled"
	oauthEmails      = "oauth_allowed_emails"
	oauthDefaultRole = "oauth_default_role"
	oauthClientIDFmt = "oauth_%s_client_id"
)

// UnfoldOIDC is the inverse of the OIDC fold: the oauth_* HEAD names that the
// canonical core.auth.oidc.providers list determines, each with its value. The
// client secrets are not among them (the entry holds a reference; the secret
// moves by name).
//
// No entries means sign-in is off (the fold builds none when it is off, since
// an entry would turn SSO on): the map holds oauth_enabled=false alone, and
// leaves HEAD's client ids and allow-list where they are. With entries the map
// holds oauth_enabled=true, both providers' client ids (a provider with no
// entry is ""), and oauth_allowed_emails ("" when no entry has an allow-list).
// oauth_default_role is present only when the entries carry a default_role.
//
// HEAD holds one allow-list and one default role for both providers, so entries
// that disagree on either, an unknown or repeated provider id and an entry
// with no client id are refused with ErrNotRepresentable. An entry's kind,
// issuer, client_secret and any other field are ignored.
func UnfoldOIDC(entries json.RawMessage) (map[string]json.RawMessage, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(entries, &raw); err != nil {
		return nil, fmt.Errorf("%w: oidc-fold: want a list of provider entries", ErrConvertInput)
	}
	if len(raw) == 0 {
		return map[string]json.RawMessage{oauthEnabled: json.RawMessage(`false`)}, nil
	}
	type entry struct {
		ID            string   `json:"id"`
		ClientID      string   `json:"client_id"`
		AllowedEmails []string `json:"allowed_emails"`
		DefaultRole   string   `json:"default_role"`
	}
	unrep := func(what string) error { return fmt.Errorf("%w: oidc-fold: %s", ErrNotRepresentable, what) }
	ids := map[string]string{}
	var emails []string
	var role string
	for i, r := range raw {
		var e entry
		if err := json.Unmarshal(r, &e); err != nil {
			return nil, fmt.Errorf("%w: oidc-fold: want a provider entry object", ErrConvertInput)
		}
		known := false
		for _, p := range OIDCProviders {
			known = known || p.ID == e.ID
		}
		if !known {
			return nil, unrep("HEAD knows two providers")
		}
		if _, dup := ids[e.ID]; dup {
			return nil, unrep("a provider is listed twice")
		}
		if e.ClientID == "" {
			return nil, unrep("an entry has no client id")
		}
		ids[e.ID] = e.ClientID
		cleaned := make([]string, 0, len(e.AllowedEmails))
		for _, m := range e.AllowedEmails {
			cleaned = append(cleaned, strings.TrimSpace(m))
		}
		if i == 0 {
			emails, role = cleaned, e.DefaultRole
			continue
		}
		if !slices.Equal(emails, cleaned) {
			return nil, unrep("HEAD holds one allow-list for both providers")
		}
		if role != e.DefaultRole {
			return nil, unrep("HEAD holds one default role for both providers")
		}
	}
	joined, err := joinCSV(emails, unrep)
	if err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{oauthEnabled: json.RawMessage(`true`), oauthEmails: joined}
	for _, p := range OIDCProviders {
		out[fmt.Sprintf(oauthClientIDFmt, p.ID)] = mustJSON(ids[p.ID])
	}
	if role != "" {
		out[oauthDefaultRole] = mustJSON(role)
	}
	return out, nil
}
