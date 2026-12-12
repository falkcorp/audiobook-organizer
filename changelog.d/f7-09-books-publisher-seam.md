### Changed

#### Book events go through a books-owned publisher seam (F7-09, dark)

Every site that announces a book event (import, delete, metadata applied, file
organized, duplicates merged, quarantine and release) now calls books'
`topics.Publisher` with the topic's typed payload instead of building a plugin
bus event. Until the F7-09 flip the publisher is the existing plugin event bus,
which rebuilds the same event each site sent before, so webhook deliveries and
the dedup-on-import check see no change. The dedup payloads now carry the
candidate ID as a number, as the events always did. Non-test importers of
`internal/plugin` go from 21 to 7.
