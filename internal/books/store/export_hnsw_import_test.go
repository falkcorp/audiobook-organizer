// file: internal/books/store/export_hnsw_import_test.go
// guid: eeb6c072-2171-4b3d-befb-2d4951a2b456

package store

// ImportCountCheckedForTest imports the snapshot in dir with the row counts
// alone deciding whether it is installed complete (no clean-stop marker
// check), so the external test package can pin how the counts path reads
// the snapshot's files.
func (s *HNSWEmbeddingStore) ImportCountCheckedForTest(dir string, truth func(entityType string) (int, error)) error {
	return s.importChecked(dir, truth, nil)
}
