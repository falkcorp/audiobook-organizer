// file: internal/testutil/headparams/headparams.go
// guid: 7e7cd524-671c-4384-b084-f9c88f65154c

// Package headparams decodes a run's params the way HEAD's job shells did. The
// shells live on only in tests (the *_head_test.go files), which drive the jobs'
// shared bodies through them, so this is test support and not production code.
package headparams

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

// ParamKey is the params key a HEAD resume carried a capped run's spent count
// under: the registry merged the last checkpoint into the params, and this is the
// JSON name of runcap.Checkpoint.Applied.
const ParamKey = "run_cap_applied"

// TakeRunCap takes ParamKey out of a HEAD op's params object and returns its
// value and the params without it. Params that do not carry the key come back
// unchanged byte for byte, so a strict decoder sees exactly what it always saw;
// params that do are rebuilt key by key in their own order, duplicates kept,
// so a duplicate-key check after this still sees every duplicate. Empty or
// null params, and params that are not an object, come back unchanged for the
// op's own decoder to judge.
func TakeRunCap(raw json.RawMessage) (applied int, rest json.RawMessage, err error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' || !bytes.Contains(bytes.ToLower(t), []byte(`"`+ParamKey+`"`)) {
		return 0, raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	if _, err := dec.Token(); err != nil { // '{'
		return 0, raw, nil
	}
	var out bytes.Buffer
	out.WriteByte('{')
	wrote := false
	found := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return 0, raw, nil // malformed: the op's decoder reports it
		}
		key, ok := tok.(string)
		if !ok {
			return 0, raw, nil
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return 0, raw, nil
		}
		if strings.EqualFold(key, ParamKey) {
			var n int
			if err := json.Unmarshal(val, &n); err != nil {
				return 0, raw, fmt.Errorf("%s: %w", ParamKey, err)
			}
			if n < 0 {
				return 0, raw, fmt.Errorf("%s must not be negative (got %d)", ParamKey, n)
			}
			applied, found = n, true
			continue
		}
		if wrote {
			out.WriteByte(',')
		}
		kb, _ := json.Marshal(key)
		out.Write(kb)
		out.WriteByte(':')
		out.Write(val)
		wrote = true
	}
	if !found {
		return 0, raw, nil
	}
	out.WriteByte('}')
	return applied, out.Bytes(), nil
}

// ParseDryRun decodes raw as opmode.DryRunParams and resolves it with opmode.ResolveDryRun.
// Empty raw is a preview. A malformed body is refused (with true), never
// treated as "no mode stated": a truncated or mistyped body must not run.
func ParseDryRun(opID string, raw json.RawMessage) (bool, error) {
	var p opmode.DryRunParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return true, fmt.Errorf("%s: invalid params: %w", opID, err)
		}
	}
	return opmode.ResolveDryRun(opID, p.DryRun, p.DryRunCamel)
}

// Live returns a pointer to false: the explicit live flag HEAD's automated
// callers set on a params struct so its run did not fall to the preview default.
func Live() *bool {
	f := false
	return &f
}
