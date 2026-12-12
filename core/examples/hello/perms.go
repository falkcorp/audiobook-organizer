// file: core/examples/hello/perms.go
// version: 1.0.1
// guid: a7c598d6-d584-461b-8d04-57b8bc166f4f
// last-edited: 2026-12-12

package hello

import "github.com/falkcorp/mediacore/rbac"

// PermAdmin is hello's maintenance scope, the Perms.Start and Perms.Manage of hello.count (06
// §6.12.1, §6.12.3). It is declared apart from hello.go because the whole
// permission set (PermRead, PermSettings and Manifest.Permissions) lands with
// the row that lands module.Manifest.Permissions; that row moves this
// constant into hello.go with its siblings. The manifest declares the scope
// (SEC-9 reads the live catalog and refuses a Start under one no module declared).
const PermAdmin rbac.Permission = "hello:admin"
