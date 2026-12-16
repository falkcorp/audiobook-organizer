### Fixed

#### Review-page Apply no longer refuses picks for a refreshed match or a narrated series title

Three runs of Apply on 99 reviewed books on 2026-12-16 each applied nothing.
A forced refetch while the review page was open made every pinned row read as
"reviewed candidate changed since it was shown": the pin compared a hash of the
whole cached row, which a refetch rewrites. A pin now also matches the same
provider record (same source and identifiers). And 91 books stayed
`identity_stale` on every run because they were searched by a narration title
that reads the series around the title ("Battlemage Farmer Book 5
Transformation"); an owner-reviewed apply now accepts a candidate the narration
names by series, volume and title (`util.TitleAgreesWithSeries`), with every
other gate leg unchanged. Unattended applies are unchanged.

#### The operations bell says what a metadata apply did

A finished "Apply Cached Metadata" run showed a plain green "success" even when
it applied 0 books. Its row now shows "applied N/M" (amber when nothing applied)
and the non-zero refusal reasons under the name.
