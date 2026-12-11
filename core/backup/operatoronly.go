// file: core/backup/operatoronly.go
// version: 1.0.0
// guid: 6be202df-d102-4634-b4a6-f3c77ac141b2
// last-edited: 2026-11-29

package backup

// OperatorOnlyCode is the problem code of the 403 an API route answers when it
// is asked to apply an archive (import, restore, revert) while the install is
// operator-only until an owner is set. It is one code for every such route, so a
// client can tell this refusal from a missing permission or a missing owner
// assurance, which ask for something the caller could get.
const OperatorOnlyCode = "operator_only_until_owner_set"

// OperatorOnlyMessage is the sentence of that 403. It names the class and the
// way out and nothing of the archive, the caller or the settings. The refusal
// is for every caller: no credential could meet it, so it never asks for a
// stronger one.
const OperatorOnlyMessage = "no owner is set, so a backup cannot be imported or restored through the API; set an owner first, or the operator restores on the server with storage restore-offline"
