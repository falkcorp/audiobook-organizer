// file: internal/books/cutover/m6/googlebooks_limits.go
// guid: 9e42b71a-0813-4412-8bd9-ee4458da3224

package m6

import (
	"context"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/integrations"
)

// GoogleBooksLimits are HEAD's three Google Books daily-quota settings in
// effect at cutover (google_books_daily_limit, google_books_background_daily_limit
// and the legacy google_books_fallback_daily_limit; M2 moved them to
// modules.books.metadata.*). Zero is "unset", as at HEAD.
type GoogleBooksLimits struct {
	Daily, Background, Fallback int
}

// HEAD's defaults for the shared Google Books counter
// (internal/metadata/google_quota.go at the base): the API key's 1,000
// queries a day, background lookups stopping at 800.
const (
	headGoogleBooksDailyDefault      = 1000
	headGoogleBooksBackgroundDefault = 800
)

// googleBooksQuotaZone is where Google's per-day quotas roll over, midnight
// Pacific, as HEAD's dailyquota counted them.
const googleBooksQuotaZone = "America/Los_Angeles"

// isSet reports whether any of the three settings was set: with none set, the
// google-books adapter's own Meta.Limits (HEAD's defaults) apply and M6 writes
// no override.
func (l GoogleBooksLimits) isSet() bool {
	return l.Daily != 0 || l.Background != 0 || l.Fallback != 0
}

// daily resolves the settings exactly as HEAD's GoogleBooksBudgetLimits did:
// 0 is the default, a negative value is 0 (refuse), an unset background cap
// is lowered by a positive legacy fallback cap, and background never exceeds
// the total.
func (l GoogleBooksLimits) daily() (*integrations.DailyLimits, error) {
	total := l.Daily
	switch {
	case total == 0:
		total = headGoogleBooksDailyDefault
	case total < 0:
		total = 0
	}
	bg := l.Background
	switch {
	case bg == 0:
		bg = headGoogleBooksBackgroundDefault
		if l.Fallback > 0 {
			bg = min(bg, l.Fallback)
		}
	case bg < 0:
		bg = 0
	}
	zone, err := time.LoadLocation(googleBooksQuotaZone)
	if err != nil {
		return nil, fmt.Errorf("m6: the Google Books quota zone %s: %w", googleBooksQuotaZone, err)
	}
	return &integrations.DailyLimits{Total: total, Background: min(bg, total), Zone: zone}, nil
}

// carryGoogleBooksLimits sets the google-books instance's Limits.Daily from
// HEAD's settings (F7-09 R32): after the flip core's gate counts the quota by
// the instance's limits, and nothing reads the books settings any more. Only
// HEAD's own google-books row is the counter's owner: HEAD keyed the quota by
// its exact provider ID, so a row M6 renamed onto the id was an inert source
// that HEAD never counted. The settings are read once per run, on the first
// google-books row.
func (g *groupRun) carryGoogleBooksLimits(ctx context.Context, p *pending) error {
	ref := p.inst.Config.Ref
	if ref.Kind != integrations.KindMetadata || ref.Instance != "google-books" || p.renamedFrom != "" {
		return nil
	}
	if !g.googleBooksRead {
		l, err := g.m.cfg.GoogleBooksLimits(ctx)
		if err != nil {
			return fmt.Errorf("m6: read the Google Books daily limits: %w", err)
		}
		g.googleBooks, g.googleBooksRead = l, true
	}
	if !g.googleBooks.isSet() {
		return nil
	}
	d, err := g.googleBooks.daily()
	if err != nil {
		return err
	}
	lim := integrations.Limits{}
	if p.inst.Config.Limits != nil {
		lim = *p.inst.Config.Limits
	}
	lim.Daily = d
	p.inst.Config.Limits = &lim
	g.m.report(Entry{Kind: "note", ID: ref.String(), Detail: fmt.Sprintf("HEAD's Google Books daily limits carried as the instance's daily quota: total %d, background %d, day boundary %s", d.Total, d.Background, googleBooksQuotaZone)})
	return nil
}
