// file: internal/repairs/guards_dotdot_test.go
// version: 1.0.0
// guid: 91c4d7e2-6b3a-4a58-8f0d-2e5a7c9b1d36
// last-edited: 2026-11-29

package repairs

import (
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A dangling link whose text has a ".." after a linked folder names the place
// the kernel reaches, not the one a textual join collapses it to. Here "sub"
// points into books/itunes/**, so "sub/../gone.m4b" is a file in the iTunes
// tree even though the collapsed spelling sits in a plain folder.
func TestPathResolver_DotDotAfterALinkedFolderIsApplied(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	itunes := filepath.Join(root, "books", "itunes", "Real")
	deep := filepath.Join(itunes, "deep")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	sub := filepath.Join(plain, "sub")
	require.NoError(t, os.Symlink(deep, sub))
	require.NoError(t, os.WriteFile(filepath.Join(plain, "afile.m4b"), []byte("x"), 0o644))

	for name, text := range map[string]string{
		"relative": "sub/../gone.m4b",
		"absolute": sub + "/../gone.m4b",
		"doubled":  "sub//./../gone.m4b",
	} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(plain, "dead-"+name+".m4b")
			require.NoError(t, os.Symlink(text, link))
			k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{link}, "")
			require.Equal(t, SkipITunes, k, "%s: %s", link, why)
		})
	}
	// Nested: a link to a link with such a text.
	hop := filepath.Join(plain, "hop.m4b")
	require.NoError(t, os.Symlink("sub/../gone.m4b", hop))
	outer := filepath.Join(plain, "outer.m4b")
	require.NoError(t, os.Symlink(hop, outer))
	k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{outer}, "")
	require.Equal(t, SkipITunes, k, why)
}

// Controls: a ".." after a plain folder stays plain, and a leading ".." still
// reaches the iTunes tree.
func TestPathResolver_DotDotAfterAPlainFolderStaysPlain(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	itunes := filepath.Join(root, "books", "itunes", "Real")
	require.NoError(t, os.MkdirAll(itunes, 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(filepath.Join(plain, "inner"), 0o755))

	plainLink := filepath.Join(plain, "dead-plain.m4b")
	require.NoError(t, os.Symlink("inner/../gone.m4b", plainLink))
	k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{plainLink}, "")
	require.Empty(t, k, why)

	leading := filepath.Join(plain, "dead-leading.m4b")
	require.NoError(t, os.Symlink("../../books/itunes/Real/gone.m4b", leading))
	k, why = GuardBookPathsWith(NewPathResolver(), "b", []string{leading}, "")
	require.Equal(t, SkipITunes, k, why)
}

// A ".." after something the kernel cannot walk through cannot be placed, so
// the guard refuses (the path is unreadable to it) rather than judge a guess.
func TestPathResolver_DotDotAfterANonFolderIsDoubt(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	file := filepath.Join(plain, "afile.m4b")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))

	for name, text := range map[string]string{
		"a file":    "afile.m4b/../gone.m4b",
		"a missing": "nope/../gone.m4b",
	} {
		link := filepath.Join(plain, "dead-"+name+".m4b")
		require.NoError(t, os.Symlink(text, link))
		k, _ := GuardBookPathsWith(NewPathResolver(), "b", []string{link}, "")
		require.Equal(t, SkipGuardUnreadable, k, name)
	}
}

// The joined spelling of a dead link's text is still protected: a link whose
// text has a ".." protects at least what it protected when the text was only
// joined to the link's folder, and what the kernel reaches too. Each row pairs
// a spelling the guard must still match (the joined one) with a real target
// that is neutral, so only the joined spelling can trigger it.
func TestFollow_DotDotKeepsTheJoinedSpellingProtected(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	neutral := filepath.Join(root, "lib", "Neutral")
	require.NoError(t, os.MkdirAll(filepath.Join(neutral, "plain"), 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	require.NoError(t, os.Symlink(neutral, filepath.Join(plain, "Doctor Who")))
	itunes := filepath.Join(root, "books", "itunes")
	require.NoError(t, os.MkdirAll(itunes, 0o755))
	require.NoError(t, os.Symlink(neutral, filepath.Join(itunes, "sub")))

	for _, tc := range []struct{ name, text, want string }{
		{"franchise folder, dotdot", "Doctor Who/plain/../gone.m4b", SkipOwnerManual},
		{"franchise folder, no dotdot", "Doctor Who/gone.m4b", SkipOwnerManual},
		{"iTunes-spelled, dotdot", filepath.Join(itunes, "sub") + "/plain/../gone.m4b", SkipITunes},
		{"iTunes-spelled, no dotdot", filepath.Join(itunes, "sub") + "/gone.m4b", SkipITunes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(plain, "dead-"+tc.name+".m4b")
			require.NoError(t, os.Symlink(tc.text, link))
			k, why := GuardBookPathsWith(NewPathResolver(), "b", []string{link}, "")
			require.Equal(t, tc.want, k, why)
		})
	}
}

// Links that point at each other through ".." texts end the walk: a link on
// the walk's current path is a loop, which points nowhere.
func TestFollow_DotDotLinkLoopTerminates(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	deep := filepath.Join(root, "lib", "Neutral", "deep")
	require.NoError(t, os.MkdirAll(deep, 0o755))
	plain := filepath.Join(root, "lib", "Plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	require.NoError(t, os.Symlink(deep, filepath.Join(plain, "sub")))
	a, b := filepath.Join(plain, "a.m4b"), filepath.Join(plain, "b.m4b")
	require.NoError(t, os.Symlink("sub/../b.m4b", a))
	require.NoError(t, os.Symlink("sub/../a.m4b", b))
	done := make(chan struct{})
	go func() {
		defer close(done)
		GuardBookPathsWith(NewPathResolver(), "b", []string{a}, "")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the walk of two links that name each other did not end")
	}
}

// A link whose folder is gone by the time its text is applied is doubt: where
// a relative text starts is unknown, and the link's own textual folder is a
// guess.
func TestFollow_VanishedLinkFolderIsDoubt(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r := NewPathResolver()
	r.readlink = func(string) (string, error) { return "gone.m4b", nil }
	w := newResolveWalk()
	out, err := r.follow(filepath.Join(root, "vanished", "L.m4b"), w)
	require.Error(t, err)
	require.Empty(t, out, "no textual guess of the folder is returned")
}

// branchingDotDotChain builds n+1 levels of dead links h0..hn in two folders,
// A and B. At every level both A/h_i and B/h_i name the next level through a
// ".." after a linked folder, so each link's joined spelling is A/h_(i+1) and
// its applied one is B/h_(i+1): without a shared budget and a memo the walk
// forks twice per level (2^n). The last level's links point at tail(root). It
// returns the first link.
func branchingDotDotChain(t *testing.T, n int, tail func(root string) string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	a, b := filepath.Join(root, "lib", "A"), filepath.Join(root, "lib", "B")
	require.NoError(t, os.MkdirAll(filepath.Join(b, "deep"), 0o755))
	require.NoError(t, os.MkdirAll(a, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(b, "deep"), filepath.Join(a, "sub")))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "books", "itunes"), 0o755))
	for i := 0; i <= n; i++ {
		textA, textB := tail(root), tail(root)
		if i < n {
			next := "h" + strconv.Itoa(i+1) + ".m4b"
			textA = "sub/../" + next
			textB = filepath.Join(a, "sub") + "/../" + next
		}
		require.NoError(t, os.Symlink(textA, filepath.Join(a, "h"+strconv.Itoa(i)+".m4b")))
		require.NoError(t, os.Symlink(textB, filepath.Join(b, "h"+strconv.Itoa(i)+".m4b")))
	}
	return filepath.Join(a, "h0.m4b")
}

// guardWithin runs the guard on link and fails instead of hanging if it does
// not finish.
func guardWithin(t *testing.T, res *PathResolver, link string) (kind, why string) {
	t.Helper()
	type verdict struct{ kind, why string }
	done := make(chan verdict, 1)
	go func() {
		k, w := GuardBookPathsWith(res, "b", []string{link}, "")
		done <- verdict{k, w}
	}()
	select {
	case v := <-done:
		return v.kind, v.why
	case <-time.After(20 * time.Second):
		t.Fatal("the walk did not finish: links that fork at every hop must be bounded")
		return "", ""
	}
}

// countingResolver counts the links the resolver reads.
func countingResolver() (*PathResolver, func() int) {
	r := NewPathResolver()
	var n atomic.Int64
	orig := r.readlink
	r.readlink = func(p string) (string, error) { n.Add(1); return orig(p) }
	return r, func() int { return int(n.Load()) }
}

// About 30 levels of ".." through a linked folder, two ways to read each: the
// walk finishes within a step count linear in the chain (each link is read
// once however many paths lead to it), and still reaches the iTunes tree at
// the end.
func TestFollow_BranchingDotDotChainIsBoundedAndStillFindsITunes(t *testing.T) {
	const n = 30
	start := branchingDotDotChain(t, n, func(root string) string { return filepath.Join(root, "books", "itunes", "gone.m4b") })
	res, reads := countingResolver()
	k, why := guardWithin(t, res, start)
	require.Equal(t, SkipITunes, k, why)
	require.LessOrEqual(t, reads(), 2*n+1, "each link is read once, not once per path to it")
}

// Past the shared budget the walk gives up: the row is refused as unreadable
// (doubt), and the resolver has not read more links than the budget.
func TestFollow_BranchingDotDotChainPastTheBudgetIsDoubt(t *testing.T) {
	n := maxLinkHops // 2*(n+1) distinct links: more than the budget
	start := branchingDotDotChain(t, n, func(string) string { return "gone.m4b" })
	res, reads := countingResolver()
	k, why := guardWithin(t, res, start)
	require.Equal(t, SkipGuardUnreadable, k, why)
	require.LessOrEqual(t, reads(), maxLinkHops, "every step either spelling takes spends from one budget")
}

// loopCutFixture builds a link whose answer, walked first from one spelling,
// is cut short by a loop back to a link still on the walk's stack, and which
// the other spelling then reaches with a remainder rejoined. Under lib/: A/sub
// points at B/deep, so a "sub/../x" text in A names B/x where the kernel
// applies it. A/X = "sub/../Y" names A/Y (joined) and B/Y (applied); B/Y
// points at books (absent); the links named by between run from A/Y back to
// A/X. A/h = "X", and B/h names A/Y/itunes/gotham.m4b. The start link A/S =
// "sub/../h" reaches A/h first (joined), which walks A/X and through it A/Y
// while A/X is on the stack, and B/h second (applied), which reaches A/Y again
// with "itunes/gotham.m4b" to rejoin. The kernel resolves A/S to
// books/itunes/gotham.m4b: A/S -> B/h -> A/Y/... -> A/X/... -> B/Y/... -> books.
func loopCutFixture(t *testing.T, between ...string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	a, b := filepath.Join(root, "lib", "A"), filepath.Join(root, "lib", "B")
	require.NoError(t, os.MkdirAll(filepath.Join(b, "deep"), 0o755))
	require.NoError(t, os.MkdirAll(a, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(b, "deep"), filepath.Join(a, "sub")))
	require.NoError(t, os.Symlink("sub/../Y", filepath.Join(a, "X")))
	chain := append([]string{"Y"}, between...)
	for i, name := range chain {
		next := "X"
		if i+1 < len(chain) {
			next = chain[i+1]
		}
		require.NoError(t, os.Symlink(next, filepath.Join(a, name)))
	}
	require.NoError(t, os.Symlink(filepath.Join(root, "books"), filepath.Join(b, "Y")))
	require.NoError(t, os.Symlink("X", filepath.Join(a, "h")))
	require.NoError(t, os.Symlink(filepath.Join(a, "Y", "itunes", "gotham.m4b"), filepath.Join(b, "h")))
	start := filepath.Join(a, "S")
	require.NoError(t, os.Symlink("sub/../h", start))
	return start
}

// A link whose walk was cut by a loop back to a link above it on the stack is
// not answered from memory when it is reached again from elsewhere: its cut
// answer lacks what the link above it leads to, and the remainder rejoined to
// it there reaches the iTunes tree. "direct" is the cut one link below the
// reached link; "one more hop" puts a link between them, so the reached link
// learns of the cut only from the link it walked.
func TestFollow_LoopCutAnswerIsNotRemembered(t *testing.T) {
	for name, between := range map[string][]string{
		"direct":       nil,
		"one more hop": {"Z"},
	} {
		t.Run(name, func(t *testing.T) {
			start := loopCutFixture(t, between...)
			k, why := guardWithin(t, NewPathResolver(), start)
			require.Equal(t, SkipITunes, k, why)
		})
	}
}

// A chain whose every link loops back to its first: nothing in it can be
// remembered (each answer depends on the first link being on the stack), so
// each link is walked again from every spelling that reaches it. The shared
// budget still ends the walk, as doubt.
func TestFollow_UnrememberedLoopChainPastTheBudgetIsDoubt(t *testing.T) {
	var first string
	start := branchingDotDotChain(t, 30, func(root string) string {
		first = filepath.Join(root, "lib", "A", "h0.m4b")
		return first
	})
	require.Equal(t, first, start)
	res, reads := countingResolver()
	k, why := guardWithin(t, res, start)
	require.Equal(t, SkipGuardUnreadable, k, why)
	require.LessOrEqual(t, reads(), maxLinkHops, "every step either spelling takes spends from one budget")
}

// A link whose only loop cut points back at itself has the same answer
// whichever path reaches it, so it is remembered: a chain ending in a link
// that names itself is still read once per link.
func TestFollow_SelfLoopAnswerIsRemembered(t *testing.T) {
	const n = 30
	start := branchingDotDotChain(t, n, func(root string) string {
		return filepath.Join(root, "lib", "A", "h"+strconv.Itoa(n)+".m4b")
	})
	res, reads := countingResolver()
	k, why := guardWithin(t, res, start)
	require.Empty(t, k, "a loop points nowhere, so nothing protected is reached: %s", why)
	require.LessOrEqual(t, reads(), 2*n+1, "a link cut only by a loop back to itself is read once")
}
