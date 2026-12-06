// file: core/tasks/perms.go
// version: 1.2.0
// guid: 9cf11d04-c704-493a-9c9a-568cf39ef46a
// last-edited: 2026-12-06

package tasks

import (
	"encoding/json"
	"time"

	"github.com/falkcorp/mediacore/rbac"
)

// Permissions is who may act on a definition's runs. Each field is an
// rbac.Requirement (05-rbac §3.1; zero value invalid there, so "zero" below
// means "field omitted, default applied by tasks").
type Permissions struct {
	Start rbac.Requirement // required; own-namespace or core scopes only (05-rbac §4 R3 rule)

	// Manage is the standing right over this kind's existing runs, required of
	// every kind (owner ruling 2026-11-22: HEAD's v1 operations control routes
	// are gated behind settings.manage, and a kind states its own equivalent;
	// v3's cancel admits the starter or scan.trigger plus the definition's
	// permissions, and that arm narrows to this rule at the cutover). A
	// caller must satisfy Manage AND the operation's own requirement to cancel
	// or discard a run (Cancel, omitted = Start) or to decide or approve one
	// (Approve, for decide omitted = Start). Neither the run's own actor nor a
	// holder of core:tasks.manage alone passes without it. It must be a scoped
	// requirement (rbac.AllOf, rbac.AnyOf or rbac.Need) of own-namespace or core
	// scopes: Public and AnyAuthenticated would satisfy anyone, so a kind that
	// names one is refused at registration, as a kind that names none is. It
	// gates no start.
	Manage rbac.Requirement

	Cancel  rbac.Requirement // omitted = Start; ANDed with Manage (no run's-own-actor arm, owner ruling 2026-11-22)
	Approve rbac.Requirement // required iff Approval != nil (always for Fixer); ANDed with Manage
	View    rbac.Requirement // omitted = rbac.Need("core:tasks.view")

	// StartableByViewers is a reviewed reason allowing Start to be satisfied by
	// a view-class scope (05-rbac PermissionSpec.Class). Empty = refused (SEC-9).
	StartableByViewers string

	// OwnerRouteOnly is a reviewed reason this kind is started only through its
	// owner's own route, never through the generic POST /definitions/{kind}/runs.
	// The owner's route enforces gates a definition cannot state (an interactive
	// session, a refusal answered before a run exists), and the generic route
	// would enqueue the kind without them. Empty = startable through both. The
	// definitions listing reports can_start false for such a kind.
	OwnerRouteOnly string

	// ParamRequirement is what the params of an EXISTING run add to what acting
	// on it needs: a definition whose params can ask for more than its Start
	// requirement covers (a write-back that renames files when its params say
	// so, under a start that only needs to edit metadata) states that here, and
	// the task API's decide route (resume, finish) asks it of the caller against
	// the run's stored params before it hands the decision to the executor. Drop
	// is not asked: it undoes nothing and moves nothing. The zero Requirement
	// asks nothing more.
	//
	// It must fail closed: params it cannot read return a requirement, not the
	// zero value, because the decision would go ahead on a run whose params the
	// run itself would not read either. Nil asks nothing.
	ParamRequirement func(params json.RawMessage) rbac.Requirement

	// SystemStart is a reviewed reason the OWNER module's system actor may start
	// this kind, past Start, when the executor itself began the start on the
	// system's behalf. A module system actor never holds core:admin or an
	// AuthRequired scope (SEC2-15, COR3-10), so a kind whose Start asks for one
	// (core:system.manage, as the settings.manage expansion does) could otherwise
	// never be started by the scheduler, by its owner's outbox consumer or by a
	// run of the system's own: the start would be refused ErrNotPermitted, a
	// scheduled fire would never run and an outbox message would dead-letter.
	//
	// It is not a Start requirement and no person gains anything from it: a person
	// or an API key that starts the kind is judged on Start alone, flag or not.
	// The exemption applies to a start only when ALL of these hold:
	//
	//   - the kind carries this reason;
	//   - the actor is the system actor of the module that owns the kind;
	//   - the start's origin is one the executor established itself, which no
	//     StartRequest field, option, header or context value can claim: the
	//     scheduler's tick (a kind that declares a Schedule), the relay's dispatch
	//     of one of the owner's outbox consumers, or an rc.Enqueue made by a
	//     running run of the SAME module that was itself started from one of those
	//     origins (a child of a person's run keeps the person's authority), or,
	//     for a kind that declares Debounce (which must carry this reason), the
	//     executor's own flush of the subjects the kind held, and the module's own
	//     system actor adding subjects to it. A person's or an API key's arrival
	//     is judged on Start; the flush's own children are judged on Start too.
	//
	// The kernel checks at boot (P7) that the flag and these origins agree: a kind
	// that has one of them and no flag is refused, and so is a flag with none of
	// them. Empty = not granted.
	SystemStart string

	// RouteStarts are the owner module's own routes that start this kind with
	// their own gate in place of Start (F5-18 RouteStarts; design
	// task-start-app-corequirement 4.1 step 2). Keyed by arm name. A start names
	// an arm through StartRequest.Route, and the executor honours it only on a
	// ModuleClient of this kind's own module serving a request principal: the
	// start is judged on the arm's Req alone (Start is not asked), records the
	// origin route:<name>, and skips the app's start floor. A child the run
	// enqueues is covered by the arm's Req, never by Start plus the floor. An
	// arm the kind does not declare is refused. A kind with an Approval declares
	// none (P7): a route-started plan never reaches approve. Nil = no arm.
	RouteStarts map[string]RouteStart
}

// RouteStart is one RouteStarts arm: the route it stands for (display and
// audit) and the requirement the route's own gate asks, which replaces Start
// for a start made through it. Req names scopes (rbac.AllOf, rbac.AnyOf or
// rbac.Need) of the module's own namespace or core's.
type RouteStart struct {
	Route string
	Req   rbac.Requirement
}

// Approval says a Live run needs a person's recorded decision first.
type Approval struct {
	PlanRequired bool          // Live start must name a Preview run (plan_ref) of the same kind
	MaxPlanAge   time.Duration // 0 = 7 days (the v3 ops package's approval.go:29-30)
}

// DefaultMaxPlanAge is Approval.MaxPlanAge when it is zero. Name coined by F2-01
// (v3 kept the same constant, the v3 ops package's approval.go:30).
const DefaultMaxPlanAge = 7 * 24 * time.Hour
