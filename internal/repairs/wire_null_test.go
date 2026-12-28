// file: internal/repairs/wire_null_test.go
// guid: 9a4e1d62-3b85-4c07-8d19-f26c0e7a5b43

package repairs

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The generated TypeScript types book_ids, rows and the tallies as non-null;
// these tests pin the server side of that promise.

type noBookIDsFixer struct {
	trimFixer
	rows []Row
}

func (f *noBookIDsFixer) Plan(context.Context, json.RawMessage, Reporter) ([]Row, error) {
	return f.rows, nil
}

func marshalMap(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func TestRunPlan_NilBookIDsAndNoRowsMarshalAsEmptyArrays(t *testing.T) {
	s := newMemStore()
	f := &noBookIDsFixer{s: s, rows: []Row{{RowID: "r1", Title: "t", Reason: "x",
		Risk: RiskLow, Fingerprint: "fp"}}}
	res := planFor(t, s, f)
	// The rows reach the SPA through the rows endpoint (RowsPage).
	page, err := res.Page("op", FilterAll, "", 0, 10)
	require.NoError(t, err)
	var rows []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(marshalMap(t, page)["rows"], &rows))
	require.JSONEq(t, `[]`, string(rows[0]["book_ids"]), "a row built without BookIDs must not marshal null")

	f.rows = nil
	res = planFor(t, s, f)
	m := marshalMap(t, res)
	require.JSONEq(t, `{}`, string(m["skipped_by_kind"]))
	require.NotContains(t, m, "rows", "the stored summary carries no rows")
	page, err = res.Page("op", FilterAll, "", 0, 10)
	require.NoError(t, err)
	require.JSONEq(t, `[]`, string(marshalMap(t, page)["rows"]))
}

func TestPlanResult_NormalizeCoversStoredNulls(t *testing.T) {
	var p PlanResult
	require.NoError(t, json.Unmarshal([]byte(`{"fixer_id":"x","skipped_by_kind":null}`), &p))
	p.Rows = []Row{{RowID: "r"}} // a row with no book_ids
	p.normalize()
	page, err := p.Page("op", FilterAll, "", 0, 10)
	require.NoError(t, err)
	m := marshalMap(t, page)
	require.JSONEq(t, `{}`, string(m["skipped_by_kind"]))
	var rows []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(m["rows"], &rows))
	require.JSONEq(t, `[]`, string(rows[0]["book_ids"]))
}
