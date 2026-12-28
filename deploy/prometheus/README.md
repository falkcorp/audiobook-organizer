<!-- file: deploy/prometheus/README.md -->
<!-- guid: e3f4a5b6-c7d8-4e9f-0a1b-2c3d4e5f6a7b -->

# Prometheus scrape config + alert rules (OPS-4, OPS-5)

This directory contains **examples/snippets**, not a turnkey Prometheus
install. audiobook-organizer serves `/metrics`, but nothing in this repo
scrapes it or alerts on it. These files close that gap by giving an operator
something to plug into their own Prometheus + Alertmanager install.

> **`/metrics` now requires authentication.** It was previously anonymous as an
> accepted risk (pen-test MED-1) on two grounds, both of which turned out to be
> wrong: that Prometheus cannot authenticate — it can, via
> [`authorization` / `bearer_token_file` / `basic_auth` / `oauth2`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/) —
> and that the endpoint would be restricted at the network layer instead. That
> restriction was never built; the server listens on `0.0.0.0`, so `/metrics`
> was readable by any host on the LAN without a credential.
>
> Scrape it with an `abk_` API key as a bearer token. `scrape-config.yml` shows
> the exact stanza and how to store the key so rotation needs no config reload.
> Any authenticated identity may read it — the payload is aggregate counters and
> Go runtime stats, with no per-book or per-user labels.

- `scrape-config.yml` — a `scrape_configs:` entry to merge into an existing
  `prometheus.yml`.
- `alert-rules.yml` — a `groups:` rule file covering operation failure
  rate, AI-backend availability, memory pressure (tied to the real 12G
  `MemoryMax` cgroup limit), service down/unreachable, and disk space (the
  disk rule requires `node_exporter`, called out explicitly in the file).
- `recording-rules.yml` — a `groups:` rule file with the
  `audiobook_organizer_compat` group (currently
  `audiobook_organizer:ops_items_by_op_type:sum`, per-operation item totals
  under the old `op_type` label name).

**Job metrics.** Core's executor serves the job families
(`audiobook_organizer_ops_runs_total`, `..._ops_run_duration_seconds`,
`..._ops_items_total`, `..._ops_inflight`, `..._ops_progress_age_seconds`,
`..._ops_progress_timeout_seconds`, `..._ops_zombies`), labelled `def_id` = the
job's kind. `AudiobookOrganizerOpFailuresHighV2` and `AudiobookOrganizerOpStalledV2`
read them. The original rules and the series they read (`operations_failed_total`,
`op_items_processed`) were removed with the old job system; nothing had written
those series since jobs moved to core.

A run stopped by its kind's `Timeout` is `ops_runs_total{outcome="timed_out"}` and
counts as a failure. `..._ops_zombies` is the number of stopped runs whose goroutine
outlived the abandon grace and has not returned; no alert reads it.

The stall rule fires when a kind's most idle executing run has reported no progress
for longer than that kind's own silence budget (`..._ops_progress_timeout_seconds`),
with a 30-minute floor, and a heartbeat that repeats the same value counts as
progress. So it asks "did the watchdog fail to stop this run?".

`alert-rules.test.yml` holds `promtool test rules` cases for V2 (a synthetic
`example.2h-def` with a 2h budget, longer than any real def declares now, silent 60 minutes stays quiet; a default def silent 40 minutes fires). Run
`promtool test rules alert-rules.test.yml` from this directory; the Go test
`internal/telemetrypolicy` `TestPromRules_Promtool` runs it when `promtool` is on
`PATH`.

Neither file is installed, run, or evaluated by this repo. See
[`docs/system/runbooks.md`](../../docs/system/runbooks.md), section
"Monitoring & Alerting Runbook", for the install/merge/reload procedure.
