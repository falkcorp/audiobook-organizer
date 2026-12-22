// file: internal/plugins/maintenance/combined_author_applied.go
// guid: ecb4ac1b-2938-4060-9671-d2600bbfe9a1

package maintenance

import (
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authorevidence"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// combinedAppliedParts turns the applied metadata's author list into the
// parts that replace record recName, or says in why what evidence is missing.
// held is the skip kind to file the row under, "" for the caller's own.
//
// A list is the record's split only when it names someone the record names (a
// wrong match lists somebody else entirely); a title-shaped record names
// nobody, so the check does not apply to it. Each listed author resolves by
// Audible author ASIN first, then by name. A name that fits two live records,
// or whose one record belongs to another Audible author, is a namesake: held.
func combinedAppliedParts(store OpsStore, idx *combinedAuthorIndex, applied authorevidence.AppliedAuthors, recName string, title bool,
	inRec map[int]bool, creditedByKey map[string]int, credits []database.BookAuthor,
) (parts []combinedPart, held, why string, err error) {
	if applied.Missing != "" {
		return nil, "", applied.Missing, nil
	}
	credited := map[int]bool{}
	for _, ba := range credits {
		if combinedIsAuthorRole(ba.Role) && !inRec[ba.AuthorID] {
			credited[ba.AuthorID] = true
		}
	}
	var listed, unusable []string
	shares := false
	seen := map[string]bool{}
	for _, a := range applied.Authors {
		listed = append(listed, a.Name)
		shares = shares || combinedNamesPerson(recName, a.Name)
		name, ok := authorcredit.CleanGate(a.Name)
		if !ok || authorcredit.IsCollectiveCredit(name) || authorcredit.HasSeparator(name) {
			unusable = append(unusable, a.Name)
			continue
		}
		key := authorcredit.LettersKey(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		p := combinedPart{name: name}
		byASIN, ferr := authorcredit.FindByASIN(store, a.ASIN)
		if ferr != nil {
			return nil, "", "", ferr
		}
		if byASIN != nil && (inRec[byASIN.ID] || idx.combined[byASIN.ID]) {
			byASIN = nil // the combined record took the ASIN; it is not the person
		}
		if byASIN != nil {
			p.pinnedID = byASIN.ID
			if credited[byASIN.ID] {
				p.creditedID = byASIN.ID
			}
			parts = append(parts, p)
			continue
		}
		namesakes := combinedVariants(idx, name)
		if len(namesakes) > 1 {
			return nil, swapSkipAmbiguousAuthor, fmt.Sprintf("the applied metadata lists %q, and %d authors in the library have that name", a.Name, len(namesakes)), nil
		}
		if a.ASIN != "" && len(namesakes) == 1 && len(namesakes[0].ASINs) > 0 {
			return nil, swapSkipAmbiguousAuthor, fmt.Sprintf("the applied metadata lists %q (Audible author %s), but the author of that name in the library (id %d) is a different Audible author",
				a.Name, a.ASIN, namesakes[0].ID), nil
		}
		p.creditedID = creditedByKey[key]
		parts = append(parts, p)
	}
	switch {
	case !title && !shares:
		return nil, "", fmt.Sprintf("the applied metadata lists %s, none of whom the record names", strings.Join(listed, ", ")), nil
	case len(unusable) > 0:
		return nil, "", fmt.Sprintf("the applied metadata lists %s, which is not one person's name", strings.Join(unusable, ", ")), nil
	}
	return parts, "", "", nil
}

// combinedNamesPerson reports whether every word of person's name is a word
// of recName, in any order ("Le Guin, Ursula K." names "Ursula K. Le Guin").
func combinedNamesPerson(recName, person string) bool {
	words := func(s string) []string {
		var out []string
		for _, w := range strings.Fields(strings.NewReplacer(",", " ", ";", " ", ".", " ", "&", " ", "/", " ").Replace(s)) {
			if k := authorcredit.LettersKey(w); k != "" {
				out = append(out, k)
			}
		}
		return out
	}
	rec := map[string]bool{}
	for _, w := range words(recName) {
		rec[w] = true
	}
	ws := words(person)
	for _, w := range ws {
		if !rec[w] {
			return false
		}
	}
	return len(ws) > 0
}

// combinedAppliedLine is the evidence line for what the applied metadata says.
func combinedAppliedLine(a authorevidence.AppliedAuthors) string {
	if a.Missing != "" {
		return "no applied author list: " + a.Missing
	}
	names := make([]string, len(a.Authors))
	for i := range a.Authors {
		names[i] = a.Authors[i].Name
	}
	return fmt.Sprintf("%s lists: %s", a.Source, strings.Join(names, ", "))
}

// uncreditedSingleWord returns the first one-word part of a record that no
// existing author or alias carries and no metadata provider credited to the
// book, "" when there is none. A part one letter from a credited author is
// left to evaluate, which holds it as a misspelling.
func (f *combinedAuthorFixer) uncreditedSingleWord(store OpsStore, idx *combinedAuthorIndex, bookID string, words []string,
	creditedByKey map[string]int, inRec map[int]bool, nameOf func(int) string,
) (string, error) {
	for _, w := range words {
		if creditedByKey[authorcredit.LettersKey(w)] != 0 || len(combinedVariants(idx, w)) > 0 {
			continue
		}
		existing, err := combinedExistingPart(store, w)
		if err != nil {
			return "", err
		}
		if existing != nil && !inRec[existing.ID] && !idx.combined[existing.ID] {
			continue
		}
		if _, near := combinedNearCredited(w, creditedByKey, nameOf); near {
			continue
		}
		src, err := combinedProviderCredited(store, bookID, w)
		if err != nil {
			return "", err
		}
		if src == "" {
			return w, nil
		}
	}
	return "", nil
}

// livePinnedAuthor re-reads the author a listed part was pinned to by ASIN.
func livePinnedAuthor(store OpsStore, bookID string, p combinedPart) (*database.Author, error) {
	a, err := store.GetAuthorByID(p.pinnedID)
	if err != nil {
		return nil, fmt.Errorf("read author %d: %w", p.pinnedID, err)
	}
	if a == nil || a.ID != p.pinnedID {
		return nil, fmt.Errorf("%w: book %s: author %q (id %d) is gone", repairs.ErrChangedSincePlan, bookID, p.name, p.pinnedID)
	}
	return a, nil
}
