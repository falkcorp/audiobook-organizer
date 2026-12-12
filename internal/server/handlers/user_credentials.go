// file: internal/server/handlers/user_credentials.go
// guid: dfbcd913-98ce-4d11-bcc4-3eb6d9cbdf7d

package handlers

import database "github.com/falkcorp/audiobook-organizer/internal/books/store"

// ResolveUserCredentialWriter finds database.UserCredentialWriter (the
// field-scoped password, status and credential-epoch ops) through the store's
// decorator chain. It is a capability rather than a Store method because the
// Store width baseline may only go down.
//
// It returns nil when the store lacks it, and every caller then refuses the
// change (500) rather than fall back to a whole-row UpdateUser: a credential or
// status change that did not bump CredentialEpoch would leave every ABS session
// of the user valid.
func ResolveUserCredentialWriter(store any) database.UserCredentialWriter {
	w, ok := database.AsCapability[database.UserCredentialWriter](store)
	if !ok {
		return nil
	}
	return w
}
