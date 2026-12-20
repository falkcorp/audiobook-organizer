// file: internal/server/e2e_workflow_test.go
// guid: c9d0e1f2-a3b4-5678-cdef-901234567012

package server

import (
	"context"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestE2E_ScanAndFetchMetadata(t *testing.T) {
	env, cleanup := testutil.SetupIntegration(t)
	defer cleanup()

	// Mock Audible (Open Library and Google Books are review-only and never
	// applied by the auto-fetch, owner decision 2026-10-06)
	mockServer := testutil.MockAudibleServer(t, func(string) []testutil.AudibleTestProduct {
		return []testutil.AudibleTestProduct{testutil.AudibleHobbitProduct}
	})
	useOnlyAudible(t, mockServer.URL)

	// Create audiobook file
	env.CopyFixture("test_sample.m4b", env.ImportDir, "The Hobbit.m4b")

	// Step 1: Scan
	svc := scanner.NewScanService(env.Store)
	folderPath := env.ImportDir
	err := svc.PerformScan(context.Background(), &scanner.ScanRequest{
		FolderPath: &folderPath,
	}, logger.New("test"))
	require.NoError(t, err)

	books, err := env.Store.GetAllBooksCore(100, 0)
	require.NoError(t, err)
	require.Len(t, books, 1)
	bookID := books[0].ID

	// Step 2: Fetch metadata
	metaSvc := metafetch.NewService(env.Store)
	resp, err := metaSvc.FetchMetadataForBook(context.Background(), bookID, metafetch.Unattended)
	require.NoError(t, err)
	assert.NotNil(t, resp)

	// Step 3: Verify enrichment
	enriched, err := env.Store.GetBookByID(bookID)
	require.NoError(t, err)
	assert.NotNil(t, enriched.Publisher, "publisher should be populated from Audible")
}
