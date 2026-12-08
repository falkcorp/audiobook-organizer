// file: core/internal/executor/export_test.go
// version: 0.1.0
// guid: c679a658-c16a-4717-9b18-cdd22e40d612
// last-edited: 2026-11-28

package executor

import (
	"fmt"
	"strings"

	"github.com/falkcorp/mediacore/tasks"
)

// ServiceStager lives in the test build only until its one production caller
// (F7-09's AI router stager, core/kernel/system_start.go stageServices) lands:
// code with no production caller does not ship ahead of it, and the deadcode
// ratchet (make lint-deadcode-ratchet) fails any non-test declaration of it
// that has no non-test caller. F7-09 moves it back to origin.go, unchanged,
// next to that caller. The service origin it mints (originService) and its
// rule in admitsSystemStart stay in the production build, so the cells that
// exercise that rule (service_origin_test.go, service_items_origin_test.go)
// keep running against the real admission code.
//
// ServiceStager returns the handle a core service stages module runs through:
// the one place a service's stage carries an origin. service names the service
// (it is recorded on the run), and declares is the service's own answer to "did
// the kind's owner declare it for me" (for the AI batch poll, the catalog's apply
// kinds). A stage is admitted past Start only when ALL hold: the kind carries
// Perms.SystemStart; the actor is the system actor of the kind's own module
// (startIn stamps it); declares(kind); and the stage is made from a run of core
// itself (the poll's). The kernel is its one caller.
func ServiceStager(x tasks.Executor, service string, declares func(tasks.Kind) bool) (tasks.Stager, error) {
	e, err := executorOf(x)
	if err != nil {
		return nil, err
	}
	if service == "" || strings.Contains(service, ":") {
		return nil, fmt.Errorf("executor: a service stager needs a name without ':', got %q", service)
	}
	if declares == nil {
		return nil, fmt.Errorf("executor: service %s: a stager needs the service's declaration", service)
	}
	return stagerHandle{e: e, o: startOrigin{kind: originService, service: service, declares: declares}}, nil
}
