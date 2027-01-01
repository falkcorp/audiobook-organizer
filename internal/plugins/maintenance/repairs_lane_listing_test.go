// file: internal/plugins/maintenance/repairs_lane_listing_test.go
// guid: 7e1c9a54-2b60-4d83-a5f7-0c8d3b6e9142

package maintenance

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// laneOrder is the Repairs lane as the owner chose it on 2026-11-05: eight
// groups ordered by how often their fixers were applied, each group's fixers
// most used first, the swapped title/author fixer directly ahead of the
// junk-title fixer (it must run first), and the API-only tools last. The ids
// never change; the titles are display names only.
var laneOrder = []struct {
	id    string
	group repairs.GroupID
	title string
}{
	{fragFixerID, repairs.GroupDuplicates, "Merge chapter files into their book"},
	{"folder-books", repairs.GroupDuplicates, "Break up folder-sized books"},
	{"consolidation-leftovers", repairs.GroupDuplicates, "Merge leftover one-chapter books"},
	{"duplicate-copies", repairs.GroupDuplicates, "Merge duplicate copies of a book"},
	{mergeCleanupFixerID, repairs.GroupDuplicates, "Fix mistaken merges"},
	{partialCopiesFixerID, repairs.GroupDuplicates, "Fix copies made from unfinished downloads"},

	{"maintenance.repair-swapped-title-author", repairs.GroupTitles, "Fix swapped title and author"},
	{"maintenance.repair-junk-titles", repairs.GroupTitles, "Fix junk titles"},
	{"maintenance.reparse-folder-names", repairs.GroupTitles, "Fix titles parsed wrongly from folder names"},

	{"maintenance.repair-combined-author-credits", repairs.GroupAuthors, "Split combined author credits"},
	{"maintenance.repair-junk-authors", repairs.GroupAuthors, "Fix junk authors"},
	{"maintenance.resolve-author-conflicts", repairs.GroupAuthors, "Pick the right main author"},

	{"maintenance.author-named-series", repairs.GroupSeries, "Remove series named after people"},
	{missingSeriesFixerID, repairs.GroupSeries, "Fix books whose series was deleted"},
	{"dedup.series-prune", repairs.GroupSeries, "Merge duplicate series, remove empty ones"},

	{"maintenance.refetch-lost-candidates", repairs.GroupMetadata, "Refetch lost metadata matches"},
	{"maintenance.tag-franchise", repairs.GroupMetadata, "Tag Doctor Who, Big Finish and Torchwood"},
	{"maintenance.version-twin-metadata", repairs.GroupMetadata, "Copy metadata from another version"},
	{"maintenance.auto-filled-status", repairs.GroupMetadata, "Fix the status of books a fetch filled"},
	{outdatedNamesFixerID, repairs.GroupMetadata, "Fix files that hold an old author or series"},
	{ownerRatingsFixerID, repairs.GroupMetadata, "Copy old shared ratings to the owner"},

	{"reconcile.missing-files", repairs.GroupFiles, "Relink missing files to files on disk"},
	{bookFolderSizeFixerID, repairs.GroupFiles, "Fix books showing one file's path and size"},
	{lateFilesFixerID, repairs.GroupFiles, "Fix library copies missing late files"},
	{fileHashFixerID, repairs.GroupFiles, "Fix wrong file checksums"},
	{bookPathFixerID, repairs.GroupFiles, "Fix books stored at the wrong path"},

	{"version-group-primary-repair", repairs.GroupVersions, "Pick the main version of each book"},
	{"retired-versions", repairs.GroupVersions, "Retire trashed books into their survivor"},
	{"maintenance.relink-pre-fix-imports", repairs.GroupVersions, "Relink old imports to their versions"},
	{"maintenance.added-at-from-source", repairs.GroupVersions, "Fix the date added on organized copies"},
	{staleMergeMarksFixerID, repairs.GroupVersions, "Clear old merged marks on listed books"},
	{hiddenCopiesFixerID, repairs.GroupVersions, "Fix books whose good copy is hidden"},
	{linkCopiesFixerID, repairs.GroupVersions, "Link copies of the same book"},

	{"maintenance.scan-title-revert", repairs.GroupImports, "Revert titles a scan rewrote"},
	{"maintenance.audible-read-status", repairs.GroupImports, "Import read status from Audible"},
	{"master-list-import", repairs.GroupImports, "Import read status from a master list"},
	{importStateFixerID, repairs.GroupImports, "Fix imported books with no library state"},
}

// The 34 fixers the plugin registers are listed in exactly the owner's order,
// each under its group, and the list is the same on every call.
func TestRepairsLane_ListingOrderAndGroups(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	list := p.Repairs().List()
	require.Len(t, list, len(laneOrder), "every registered fixer is placed, none is missing from laneOrder")

	for i, want := range laneOrder {
		got := list[i]
		require.Equal(t, want.id, got.ID(), "position %d", i+1)
		require.Equal(t, want.group, got.Meta().Group, "%s group", want.id)
		require.Equal(t, want.title, got.Title(), "%s title", want.id)
	}

	again := p.Repairs().List()
	for i := range list {
		require.Equal(t, list[i].ID(), again[i].ID())
	}
}

// Group headers come out in the Groups order and each group is one run: a
// group never reappears after another one.
func TestRepairsLane_GroupsAreContiguousAndInOrder(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	var runs []repairs.GroupID
	for _, f := range p.Repairs().List() {
		g := f.Meta().Group
		if len(runs) == 0 || runs[len(runs)-1] != g {
			runs = append(runs, g)
		}
	}
	// The display order the owner chose on 2026-11-05: groups by total applies,
	// imports and one-shot tools last.
	want := []repairs.GroupID{repairs.GroupDuplicates, repairs.GroupTitles, repairs.GroupAuthors,
		repairs.GroupSeries, repairs.GroupMetadata, repairs.GroupFiles, repairs.GroupVersions, repairs.GroupImports}
	require.Equal(t, want, runs)
	require.Equal(t, repairs.GroupImports, runs[len(runs)-1], "imports and one-shot tools are always last")
}

var (
	// verbs are the fixed verb list of the naming rule; each has one meaning
	// across the lane.
	laneVerbs = []string{"Merge", "Break up", "Fix", "Split", "Remove", "Link", "Relink", "Clear", "Copy",
		"Pick", "Retire", "Tag", "Refetch", "Import", "Revert"}
	// laneJargon is what a title must not say: say what the owner sees instead.
	laneJargon = []string{"fragment", "primary", "object", "ordinal", "pre-fix", "version-group", "candidates", "consolidation"}
	// fixerIDShape matches an id such as "maintenance.repair-junk-titles".
	fixerIDShape = regexp.MustCompile(`\b(maintenance|dedup|reconcile)\.[a-z]+(-[a-z]+)*\b`)
)

// Every fixer has a group the lane knows, a rank unique inside it, a title that
// follows the naming rule and a one-line summary free of ids.
func TestRepairsLane_EveryFixerHasGroupRankTitleAndSummary(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	ranks := map[repairs.GroupID]map[int]string{}
	for _, f := range p.Repairs().List() {
		id, m, title := f.ID(), f.Meta(), f.Title()

		require.NotEmpty(t, repairs.GroupTitle(m.Group), "%s: group %q is not one of the lane's groups", id, m.Group)
		require.Positive(t, m.Rank, "%s: rank counts from 1", id)
		if ranks[m.Group] == nil {
			ranks[m.Group] = map[int]string{}
		}
		require.Empty(t, ranks[m.Group][m.Rank], "%s and %s share rank %d in %s", id, ranks[m.Group][m.Rank], m.Rank, m.Group)
		ranks[m.Group][m.Rank] = id

		require.NotEmpty(t, strings.TrimSpace(m.Summary), "%s: no summary", id)
		require.NotEmpty(t, strings.TrimSpace(f.Description()), "%s: no description", id)
		require.LessOrEqual(t, len([]rune(m.Summary)), 140, "%s: the summary is one line", id)
		require.False(t, fixerIDShape.MatchString(m.Summary), "%s: the summary names a fixer id", id)
		require.NotEqual(t, m.Summary, f.Description(), "%s: the summary is not the long description", id)

		require.LessOrEqual(t, len([]rune(title)), 45, "%s: title %q is too long", id, title)
		require.False(t, strings.ContainsAny(title, "()[]"), "%s: title %q has a bracket", id, title)
		require.False(t, fixerIDShape.MatchString(title), "%s: title %q names an id", id, title)
		for _, j := range laneJargon {
			require.NotContains(t, strings.ToLower(title), j, "%s: title %q uses jargon", id, title)
		}
		hasVerb := false
		for _, v := range laneVerbs {
			if strings.HasPrefix(title, v+" ") {
				hasVerb = true
			}
		}
		require.True(t, hasVerb, "%s: title %q does not start with a verb from the list", id, title)
		require.False(t, strings.Contains(strings.ToLower(title), "preview"), "%s: a state is a badge, not part of the title", id)
	}
}

// Nothing the lane shows names a fixer by its id: a description that points at
// another fixer does it by that fixer's title. (A description may still cite a
// maintenance job's id, which is not a fixer and has no title here.)
func TestRepairsLane_TextNamesFixersByTitleNotID(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	list := p.Repairs().List()
	for _, f := range list {
		text := map[string]string{"title": f.Title(), "description": f.Description(),
			"summary": f.Meta().Summary, "api only": f.Meta().APIOnly}
		for what, got := range text {
			for _, other := range list {
				require.NotContains(t, got, other.ID(), "%s %s names the fixer %q by id", f.ID(), what, other.ID())
			}
		}
	}
}

// A fixer whose plan refuses to start without params either names the lane form
// that collects them or says it is API only and why. Every other fixer plans
// with no params and must claim neither.
func TestRepairsLane_APIOnlyFixers(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	apiOnly := map[string]bool{
		scanTitleRevertFixerID:  true,
		masterListImportFixerID: true,
	}
	forms := map[string]repairs.InputForm{audibleReadStatusFixerID: repairs.InputFormAudibleExport}
	for _, f := range p.Repairs().List() {
		m := f.Meta()
		require.Equal(t, forms[f.ID()], m.InputForm, f.ID())
		if apiOnly[f.ID()] {
			require.NotEmpty(t, strings.TrimSpace(m.APIOnly), "%s needs params the lane cannot send", f.ID())
			require.False(t, fixerIDShape.MatchString(m.APIOnly), "%s: the tooltip names an id", f.ID())
			require.Equal(t, repairs.GroupImports, m.Group, f.ID())
		} else {
			require.Empty(t, m.APIOnly, "%s plans with no params", f.ID())
		}
	}
}

// retired-versions keeps one title whatever retire_versions_apply_enabled says;
// "Preview only" is the plan_only badge, not a title suffix.
func TestRepairsLane_RetiredVersionsTitleIsFixed(t *testing.T) {
	for _, on := range []bool{false, true} {
		f := &retiredVersionsFixer{applyEnabled: func() bool { return on }}
		require.Equal(t, "Retire trashed books into their survivor", f.Title(), "apply on = %v", on)
	}
}

// The owner retired three fixers on 2026-11-05: a trial of each found nothing
// to fix (or another fixer covers it). The plugin must not register them, so
// the lane does not list them and the engine refuses a start for their ids.
// Stored history under those ids is not rewritten, and the lane shows a link
// to one as "retired" (web useRepairsLane RETIRED_REPAIR_FIXER_IDS).
func TestRepairsLane_RetiredFixersAreNotRegistered(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	reg := p.Repairs()
	for _, id := range []string{
		"maintenance.normalize-letter-l-ordinals",
		"maintenance.relink-stale-series",
		"dedup.split-books",
	} {
		_, ok := reg.Get(id)
		require.False(t, ok, "%s is retired and must stay unregistered", id)
		for _, f := range reg.List() {
			require.NotEqual(t, id, f.ID())
		}
	}
}
