// file: core/kernel/contributions.go
// guid: 5d0b7e3a-2c41-4f86-9a1e-7b3c64e8f290

package kernel

import (
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Contributions is every contribution point a booted kernel registered, read
// back from the registries themselves (12 SC6): the config keys, permissions,
// storage owners, task kinds, event topics, metric families and routes. Each
// list is sorted by its name. It is what core/internal/cmd/coredoc writes to
// core/docs/reference/; registration is data (03 §3.3), so nothing here is
// hand-maintained.
type Contributions struct {
	ConfigKeys  []config.KeyState
	Permissions []rbac.PermissionSpec
	Storage     []storage.OwnerSpec
	TaskKinds   []TaskKindInfo
	Topics      []events.TopicSpec
	Metrics     []metrics.Family
	Routes      []httpapi.RouteInfo
}

// TaskKindInfo is one registered task kind: its owner (a module ID or
// "core"), its shape and the fields every shape shares.
type TaskKindInfo struct {
	Kind   tasks.Kind
	Owner  string
	Shape  tasks.Shape
	Common tasks.Common
}

// Contributions reads every registry this kernel built. Like IdentityServices
// it is a seam reachable only through bootseam.Seams.Built, which a production
// boot never sets: the coredoc generator is its one caller. It changes
// nothing, and a registry this boot did not build (no identity boot: no
// permission catalog; no store: no storage owners) is an empty list.
func (k *Kernel) Contributions() Contributions {
	var c Contributions
	if k.cfgBoot != nil && k.cfgBoot.store != nil {
		for _, ks := range k.cfgBoot.store.Keys() {
			ks.Effective = nil // the reference documents keys, not this boot's values
			c.ConfigKeys = append(c.ConfigKeys, ks)
		}
	}
	if _, r, ok := k.IdentityServices(); ok {
		for spec := range r.Catalog().All() {
			c.Permissions = append(c.Permissions, spec)
		}
		slices.SortFunc(c.Permissions, func(a, b rbac.PermissionSpec) int {
			return strings.Compare(string(a.Name), string(b.Name))
		})
	}
	if k.store != nil {
		c.Storage = k.storageOwners()
		slices.SortFunc(c.Storage, func(a, b storage.OwnerSpec) int {
			return strings.Compare(string(a.Owner), string(b.Owner))
		})
	}
	for _, e := range k.taskEntries() {
		if !e.enabled {
			continue
		}
		defs := append(slices.Clone(e.rec.Tasks), k.derivedBuildDefinitions(e)...)
		for _, d := range defs {
			c.TaskKinds = append(c.TaskKinds, TaskKindInfo{
				Kind: d.Kind(), Owner: string(e.man.ID), Shape: d.Shape(), Common: tasks.CommonOf(d),
			})
		}
	}
	slices.SortFunc(c.TaskKinds, func(a, b TaskKindInfo) int { return strings.Compare(string(a.Kind), string(b.Kind)) })
	if k.events != nil && k.events.bus != nil {
		for spec := range k.events.bus.Catalog().All() {
			c.Topics = append(c.Topics, spec)
		}
		slices.SortFunc(c.Topics, func(a, b events.TopicSpec) int { return strings.Compare(a.Name, b.Name) })
	}
	if k.provider != nil {
		c.Metrics = k.provider.Families()
	}
	if k.router != nil {
		for ri := range k.router.Routes() {
			c.Routes = append(c.Routes, ri)
		}
		slices.SortFunc(c.Routes, func(a, b httpapi.RouteInfo) int {
			if n := strings.Compare(a.Pattern, b.Pattern); n != 0 {
				return n
			}
			return strings.Compare(a.Method, b.Method)
		})
	}
	return c
}
