### Changed

- The previews of "remove book numbers from series names" (`series-denumber`) and
  "repair books pointing at missing series" (`series-phantom-repair`) no longer write a
  report file. The full report is now in the run's result (`report_rows`, served by
  `GET /api/v1/operations/:id/result`), so both previews claim only reads and run
  beside other work. A `reportPath` / `report_path` sent with a preview is ignored and
  logged; applying still writes the report file exactly as before, and
  `series-denumber` still refuses to apply without one.
- A path that is not allowed for the report is now refused when the apply starts, not at
  the preview.
