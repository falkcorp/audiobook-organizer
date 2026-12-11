// file: core/backup/artifact_check.go
// version: 1.0.0
// guid: d30b3a46-8fa2-4be7-9f8d-22ff5b4cfd1a
// last-edited: 2026-12-08

package backup

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// CheckArtifact reports what makes a unusable as a declared artifact
// (§5B.3.2), nil when nothing does. It is the one check: module.Registrar.Backup
// refuses a declaration with it at P6, so the archive run never meets an
// artifact it would abort on for its shape alone.
//
//   - Name and Owner make a confined archive path (no empty, "." or ".."
//     segment, no backslash); Name is one segment (a derived item is archived
//     under derived/<name>/, with no owner to separate two names).
//   - Class is one of the five; a SystemOfRecord artifact states its
//     Consistency, and a Consistency, when set, is one of the two.
//   - Exactly one source: Dir (absolute; core copies it) or a Snapshot hook. A
//     Restore hook comes only with a Snapshot hook: a Dir artifact is restored
//     by core.
func CheckArtifact(a Artifact) error {
	var errs []error
	if strings.Contains(a.Name, "/") {
		errs = append(errs, fmt.Errorf("name %q has a slash: it is one archive path segment", a.Name))
	} else if _, ok := artifactPrefix(a); !ok {
		errs = append(errs, fmt.Errorf("name %q or owner %q is not a confined archive path segment", a.Name, a.Owner))
	}
	switch a.Class {
	case SystemOfRecord, Secret, Derived, Cache, Recreatable:
	default:
		errs = append(errs, errors.New("no valid class"))
	}
	switch a.Consistency {
	case DescribedByStorage, AppendOnly:
	case ConsistencyInvalid:
		if a.Class == SystemOfRecord {
			errs = append(errs, errors.New("a system-of-record artifact must state its consistency"))
		}
	default:
		errs = append(errs, errors.New("no valid consistency"))
	}
	switch {
	case a.Dir != "" && a.Snapshot != nil:
		errs = append(errs, errors.New("both a Dir and a Snapshot hook: declare one source"))
	case a.Dir == "" && a.Snapshot == nil:
		errs = append(errs, errors.New("neither a Dir nor a Snapshot hook"))
	case a.Dir != "" && !filepath.IsAbs(a.Dir):
		errs = append(errs, fmt.Errorf("dir %q is not absolute", a.Dir))
	}
	if a.Restore != nil && a.Snapshot == nil {
		errs = append(errs, errors.New("a Restore hook without a Snapshot hook: a Dir artifact is restored by core"))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("backup: artifact %q: %w", a.Name, errors.Join(errs...))
}
