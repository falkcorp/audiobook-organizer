// file: core/log/doc.go
// guid: d6f70d80-8feb-4123-9484-02fbcdf8c070

// Package log is core's logging pipeline (05-logging): one Logging per App,
// built by New, over log/slog. It owns the output handler (text or JSON), the
// level and per-module levels, the Redactor that scrubs credentials and
// user-data paths from every record (NewRedactor, PathRule), file rotation and
// retention, and JournalStore, the interface the stored system-log journal is
// kept through.
//
// Modules do not build a Logging: they log through module.Deps.Log, a child
// logger carrying module=<id>, and add redaction rules with
// module.Registrar.LogPathRules. Nothing here touches slog.Default or any
// other process global, so many Apps can log independently in one process.
package log
