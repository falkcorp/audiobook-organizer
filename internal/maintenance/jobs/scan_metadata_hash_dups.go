// file: internal/maintenance/jobs/scan_metadata_hash_dups.go
// guid: a1000017-0000-0000-0000-000000000017

package jobs

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

func init() { maintenance.Register(&scanMetadataHashDupsJob{}) }

type scanMetadataHashDupsJob struct{}

func (j *scanMetadataHashDupsJob) ID() string       { return "scan-metadata-hash-dups" }
func (j *scanMetadataHashDupsJob) Name() string     { return "Scan Metadata Hash Dups" }
func (j *scanMetadataHashDupsJob) Category() string { return "dedup" }
func (j *scanMetadataHashDupsJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: false}
}
func (j *scanMetadataHashDupsJob) Description() string {
	return "Scan for books sharing the same metadata source hash"
}
func (j *scanMetadataHashDupsJob) CanResume() bool { return false }
func (j *scanMetadataHashDupsJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, _ bool) error {
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return err
	}
	reporter.SetTotal(len(books))
	byHash := map[string][]metadataHashDupBook{}
	for i := range books {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reporter.Increment()
		b := &books[i]
		if b.MetadataSourceHash == nil || *b.MetadataSourceHash == "" || (b.MarkedForDeletion != nil && *b.MarkedForDeletion) {
			continue
		}
		byHash[*b.MetadataSourceHash] = append(byHash[*b.MetadataSourceHash],
			metadataHashDupBook{ID: b.ID, Title: b.Title})
	}
	res := metadataHashDupsResult{Groups: []metadataHashDupGroup{}}
	for hash, dups := range byHash {
		if len(dups) < 2 {
			continue
		}
		res.TotalDuplicateBooks += len(dups)
		res.Groups = append(res.Groups, metadataHashDupGroup{Hash: hash, BookCount: len(dups), Books: firstN(dups, dupScanMaxListed)})
	}
	res.TotalGroups = len(res.Groups)
	slices.SortFunc(res.Groups, func(a, b metadataHashDupGroup) int {
		return cmp.Or(cmp.Compare(b.BookCount, a.BookCount), cmp.Compare(a.Hash, b.Hash))
	})
	res.Groups = firstN(res.Groups, dupScanMaxGroups)
	// File counts for the listed books only (at most dupScanMaxGroups*
	// dupScanMaxListed reads, so no worker pool): the row does not store one.
	for _, g := range res.Groups {
		for i := range g.Books {
			files, err := store.GetBookFiles(g.Books[i].ID)
			if err != nil {
				return fmt.Errorf("read files of book %s: %w", g.Books[i].ID, err)
			}
			for f := range files {
				if !files[f].Retired {
					g.Books[i].FileCount++
				}
			}
		}
	}
	slog.Info("scan-metadata-hash-dups complete duplicate groups", "dups", res.TotalGroups, "books", res.TotalDuplicateBooks)
	return maintenance.SetResult(ctx, res)
}

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *scanMetadataHashDupsJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
