// file: core/app/integration_legacy_routes_test.go
// guid: 5ac5d37f-8d6b-42a9-b549-d4c9a41f78a6

package app

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/secrets"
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

// Options.CutoverCatalogs' Repair reaches kernel.Config as a func that hands
// the app's func the kernel's inputs field for field, and an unset Repair stays
// nil.
func TestKernelConfig_CutoverCatalogRepair(t *testing.T) {
	var got CutoverRepair
	secretValue := func(context.Context, secrets.Name) (string, bool, error) { return "", false, nil }
	c, err := kernelConfig(Options{AppID: "gotham", CutoverCatalogs: []CutoverCatalog{
		{Module: "sage", Repair: func(_ context.Context, in CutoverRepair) error { got = in; return errors.New("rerun") }},
		{Module: "seeder"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.CutoverCatalogs) != 2 || c.CutoverCatalogs[0].Repair == nil || c.CutoverCatalogs[1].Repair != nil {
		t.Fatalf("kernel.Config.CutoverCatalogs = %+v", c.CutoverCatalogs)
	}
	err = c.CutoverCatalogs[0].Repair(t.Context(), kernel.CutoverRepair{SecretValue: secretValue})
	if err == nil || err.Error() != "rerun" || got.SecretValue == nil {
		t.Fatalf("the repair ran with %+v and returned %v", got, err)
	}
}
