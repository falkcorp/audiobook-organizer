// file: core/kernel/core_sections_validate.go
// guid: adedcea5-5d4b-4dd0-b8c2-12da76e1f988

package kernel

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"strings"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

// Section validation of the schedule keys (F2-04, 05-tasks 5T.3.8). Every
// section that holds a schedules group implements config.Validator by
// checking each tasks.ScheduleConfig key of that group with
// tasks.ScheduleConfig.Validate, so a bad value (two timings at once, a cron
// that does not parse, a daily_at that is not HH:MM, a negative every) is
// refused when config loads or applies it, not at the scheduler's first poll.
// The rule that every >= core.tasks.schedule_poll reads another key, so it
// stays the scheduler's check at poll time. These methods are in their own
// file, beside core_sections.go's declarations, so that file stays the
// key table.

// validateSchedules checks every tasks.ScheduleConfig field of group (a
// struct such as aiSchedules) and returns the failures as *config.FieldError
// on each key's path, base being the group's own path (core.ai.schedules). It
// walks the fields, so a schedule key added to a group is checked without
// editing the section's Validate; TestCoreSections_ScheduleValidation pins
// that every group is reached.
func validateSchedules(base config.Path, group any) error {
	v := reflect.ValueOf(group)
	var errs []error
	for _, f := range reflect.VisibleFields(v.Type()) {
		if f.Type != reflect.TypeFor[tasks.ScheduleConfig]() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		c, _ := v.FieldByIndex(f.Index).Interface().(tasks.ScheduleConfig)
		if err := c.Validate(); err != nil {
			errs = append(errs, &config.FieldError{Path: base + "." + config.Path(name), Err: err})
		}
	}
	return errors.Join(errs...)
}

// Validate implements config.Validator (core.ai.schedules).
func (s aiSettings) Validate() error { return validateSchedules("core.ai.schedules", s.Schedules) }

// Validate implements config.Validator (core.auth.schedules).
func (s authSettings) Validate() error {
	return validateSchedules("core.auth.schedules", s.Schedules)
}

// Validate implements config.Validator (core.backup.schedules).
func (s backupSettings) Validate() error {
	return validateSchedules("core.backup.schedules", s.Schedules)
}

// Validate implements config.Validator (core.diagnostics.schedules).
func (s diagnosticsSettings) Validate() error {
	return validateSchedules("core.diagnostics.schedules", s.Schedules)
}

// Validate implements config.Validator (core.library): the schedules, and every
// roots and mappings entry's own fields (library.RootSpec.Validate,
// library.Mapping.Validate) with no two roots of one ID. It reads nothing on
// disk: a root whose path does not resolve or overlaps another still saves and
// is registered disabled at Reload (05-library §5L.4), as before.
func (s librarySettings) Validate() error {
	errs := []error{validateSchedules("core.library.schedules", s.Schedules)}
	seen := make(map[library.RootID]int, len(s.Roots))
	for i, r := range s.Roots {
		if err := r.Validate(); err != nil {
			errs = append(errs, &config.FieldError{Path: "core.library.roots", Err: fmt.Errorf("entry %d: %w", i, err)})
			continue
		}
		if j, dup := seen[r.ID]; dup {
			errs = append(errs, &config.FieldError{Path: "core.library.roots", Err: fmt.Errorf("entry %d: root id %q is also entry %d's", i, r.ID, j)})
			continue
		}
		seen[r.ID] = i
	}
	for i, m := range s.Mappings {
		if err := m.Validate(); err != nil {
			errs = append(errs, &config.FieldError{Path: "core.library.mappings", Err: fmt.Errorf("entry %d: %w", i, err)})
		}
	}
	return errors.Join(errs...)
}

// core.log.schedules is a section of its own whose type, logjournal.Schedules,
// implements config.Validator itself (F5-15), so it has no method here.

// Validate implements config.Validator (core.integrations.schedules).
func (s integrationsSettings) Validate() error {
	return validateSchedules("core.integrations.schedules", s.Schedules)
}

// Validate implements config.Validator (core.audit.schedules).
func (s auditSettings) Validate() error {
	return validateSchedules("core.audit.schedules", s.Schedules)
}

// Validate implements config.Validator (core.storage.schedules).
func (s storageSettings) Validate() error {
	return validateSchedules("core.storage.schedules", s.Schedules)
}

// Validate implements config.Validator (core.index): a term-searcher cap below
// one would refuse every search (and the engine reads zero as its own default,
// which would hide a mistyped value).
func (s indexSettings) Validate() error {
	if s.MaxTermSearchers < 1 {
		return &config.FieldError{Path: "core.index.max_term_searchers", Err: fmt.Errorf("must be at least 1, got %d", s.MaxTermSearchers)}
	}
	return nil
}

// Validate implements config.Validator (core.tasks.schedules).
func (s tasksSettings) Validate() error {
	return validateSchedules("core.tasks.schedules", s.Schedules)
}

// Validate implements config.Validator (core.updater): the schedules, and a
// channel manifest URL that is empty or an absolute https URL with no query,
// fragment or user (manifest.New's own rule, refused here so a bad one is
// never saved).
func (s updaterSettings) Validate() error {
	var errs []error
	if err := validateSchedules("core.updater.schedules", s.Schedules); err != nil {
		errs = append(errs, err)
	}
	if s.ChannelManifestURL != "" {
		u, err := url.Parse(s.ChannelManifestURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, &config.FieldError{Path: "core.updater.channel_manifest_url",
				Err: errors.New("must be empty or an absolute https URL with no query, fragment or user")})
		}
	}
	return errors.Join(errs...)
}

// Validate implements config.Validator (core.http): the three values that
// would stop the next start if a saved one were bad, so a bad one is refused
// when config loads or applies it and never saved. The allow-list entries and
// the listen address are the ones setPerimeter and the listener refuse boot
// for; the TLS pair is the listener's both-or-neither rule. Config replaces
// the message of a section that holds a secret with a fixed one on the key's
// path (the basic gate's password makes this one), so the messages here name
// the rule and never a value.
func (s httpSettings) Validate() error {
	var errs []error
	if _, perrs := parsePeers(s.PeerAllowlist); len(perrs) > 0 {
		errs = append(errs, &config.FieldError{Path: "core.http.peer_allowlist",
			Err: fmt.Errorf("%d entries are neither a CIDR network nor an IP address", len(perrs))})
	}
	if s.Listen != "" {
		if _, _, err := net.SplitHostPort(s.Listen); err != nil {
			errs = append(errs, &config.FieldError{Path: "core.http.listen", Err: errors.New("must be host:port")})
		}
	}
	if (s.TLS.CertFile == "") != (s.TLS.KeyFile == "") {
		errs = append(errs, &config.FieldError{Path: "core.http.tls.cert_file",
			Err: errors.New("cert_file and key_file are both set or both empty")})
	}
	return errors.Join(errs...)
}

// Validate implements config.Validator (core.shutdown): the budget bounds the
// stop order, so it must be positive. Zero would stop everything at once and
// a negative value has no meaning.
func (s shutdownSettings) Validate() error {
	var errs []error
	if s.Budget.Std() <= 0 {
		errs = append(errs, &config.FieldError{Path: "core.shutdown.budget", Err: errors.New("must be a positive duration")})
	}
	return errors.Join(errs...)
}
