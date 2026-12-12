// file: core/app/integration_legacy_routes_test.go
// guid: 5ac5d37f-8d6b-42a9-b549-d4c9a41f78a6

package app

import (
	"errors"
	"reflect"
	"testing"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/kernel"
)

// Options.IntegrationLegacyRoutes reaches kernel.Config field for field, an
// empty map stays nil, and a malformed entry fails New's conversion.
func TestKernelConfig_IntegrationLegacyRoutes(t *testing.T) {
	in := IntegrationLegacyRoutes{
		integrations.KindAI: {Test: IntegrationLegacyRoute{Route: "POST /gotham/sage/probe", Until: "the owner rules"}},
		integrations.KindDownload: {
			Health: IntegrationLegacyRoute{Route: "GET /gotham/seeder/status"},
			Test:   IntegrationLegacyRoute{Route: "POST /gotham/seeder/probe"},
		},
	}
	c, err := kernelConfig(Options{AppID: "gotham", IntegrationLegacyRoutes: in}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := kernel.IntegrationLegacyRoutes{
		integrations.KindAI: {Test: kernel.IntegrationLegacyRoute{Route: "POST /gotham/sage/probe", Until: "the owner rules"}},
		integrations.KindDownload: {
			Health: kernel.IntegrationLegacyRoute{Route: "GET /gotham/seeder/status"},
			Test:   kernel.IntegrationLegacyRoute{Route: "POST /gotham/seeder/probe"},
		},
	}
	if !reflect.DeepEqual(c.IntegrationLegacyRoutes, want) {
		t.Fatalf("kernel.Config.IntegrationLegacyRoutes = %+v, want %+v", c.IntegrationLegacyRoutes, want)
	}
	in[integrations.KindAI] = IntegrationKindLegacy{}
	if c.IntegrationLegacyRoutes[integrations.KindAI].Test.Route == "" {
		t.Fatal("the kernel's map shares the app's")
	}
	off, err := kernelConfig(Options{AppID: "gotham"}, nil)
	if err != nil || off.IntegrationLegacyRoutes != nil {
		t.Fatalf("unset: %v, %v; want nil", off.IntegrationLegacyRoutes, err)
	}
	_, err = kernelConfig(Options{AppID: "gotham", IntegrationLegacyRoutes: IntegrationLegacyRoutes{
		"tracker": {Health: IntegrationLegacyRoute{Route: "GET /x"}},
	}}, nil)
	if !errors.Is(err, kernel.ErrBadLegacyRoute) {
		t.Fatalf("an unknown kind: %v, want kernel.ErrBadLegacyRoute", err)
	}
}
