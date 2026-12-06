// file: core/kernel/task_routes.go
// version: 1.0.0
// guid: 4f1c8a27-9e3d-4b6a-8c52-7d0e3b9a6f14
// last-edited: 2026-12-06

package kernel

import (
	"fmt"
	"strings"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/internal/taskhttp"
)

// mountTaskRoutes mounts core's task routes (taskhttp, /api/core/v1/tasks) on
// the router's core group (F5-18 step 5). M1 (#5077) is in the tree, so no
// cell of the parity table is wider than HEAD (anyCellWiderUntil5077). Each
// route keeps its own Perm, which stage 13 judges before the handler; the
// handlers judge the run's own Perms as well.
func mountTaskRoutes(g *httpapi.Group, srv *taskhttp.Server) error {
	return mountTaskRouteList(g, srv.Routes())
}

// describeTaskRoutes is Describe's counterpart of mountTaskRoutes: the same
// routes over a server that cannot serve, so the OpenAPI document carries them.
func describeTaskRoutes(g *httpapi.Group) error {
	return mountTaskRouteList(g, taskhttp.DescribedRoutes())
}

func mountTaskRouteList(g *httpapi.Group, routes []taskhttp.Route) error {
	for _, rt := range routes {
		path := strings.TrimPrefix(taskhttp.BasePath, g.Base()) + rt.Path
		if g.Base()+path != taskhttp.BasePath+rt.Path {
			return fmt.Errorf("kernel: task routes: group %q does not serve %s", g.Base(), taskhttp.BasePath)
		}
		httpapi.HandleRaw(g, httpapi.Route{
			Method: rt.Method, Path: path, Name: rt.Name, Perm: rt.Perm, Summary: rt.Summary,
		}, httpapi.RawDoc{}, rt.Handler)
	}
	return nil
}
