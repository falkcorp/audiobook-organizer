// file: internal/metafetch/cover_error_test.go
// guid: 3ea8b866-c803-46a3-8897-6b15ec57da8f

package metafetch

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed cover download reaches the job's result, apart from the file
// writes, which still run.
func TestFinishApplyFileWork_ReportsCoverFailure(t *testing.T) {
	boom := errors.New("cover host said 503")
	svc, calls, _ := fileWorkHarness(t, t.TempDir(), false, false, nil)
	svc.coverDownload = func(string, string, string) (string, error) { return "", boom }
	const url = "https://covers.example.test/a.jpg"

	err := svc.FinishApplyFileWork(context.Background(), "b1", url, true, true, Unattended, nil)
	require.ErrorIs(t, err, boom)
	cover, fileWork := SplitCoverError(err)
	assert.ErrorIs(t, cover, boom)
	assert.NoError(t, fileWork)
	assert.Equal(t, 1, countPrefix(*calls, "tags:"))

	symptom := errors.New("tag write failed")
	svc.tagWriter = func(context.Context, string) (int, error) { return 0, symptom }
	cover, fileWork = SplitCoverError(svc.FinishApplyFileWork(context.Background(), "b1", url, true, true, Unattended, nil))
	assert.ErrorIs(t, cover, boom)
	assert.ErrorIs(t, fileWork, symptom)
}
