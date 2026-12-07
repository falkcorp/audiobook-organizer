// file: internal/plugins/maintenance/register.go
// version: 2.1.0

// Service registry registration for the maintenance UOS plugin (W5).
//
// **Intentionally not registered.** The maintenance plugin's
// constructor takes a 25-method `ServerDeps` interface that *only*
// *server.Server implements. The interface aggregates scheduler hooks,
// dedup engine handles, AI scan store, activity writer, OpenLibrary
// service, plus a dozen other server-bound capabilities. Decomposing
// it into container services would mean registering ~15 new services
// with their own dependency wiring just so this one plugin can be
// built indirectly — a refactor that would touch every service the
// plugin reaches into.
//
// The maintenance OperationDefs (Plugin.Register) are not registered in
// production at all since the tasks flip (F5-18 step 4b): core runs each one's
// native kind. Only internal/server's HEAD-mode test fixtures register them
// (maintenance_plugin_head_test.go), until step 4c deletes the fixtures and
// these defs with HEAD's registry.
//
// Earlier revisions of this file registered a typed-nil `*Plugin`
// stub in the container so consumers could `TryGet` it. Nothing ever
// consumed that nil value — it was a placeholder for a future where
// the plugin builds from the container. Until that future arrives,
// the empty registration is just noise; deleted.

package maintenance

// No init(): see the file header.
