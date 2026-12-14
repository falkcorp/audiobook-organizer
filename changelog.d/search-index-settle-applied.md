### Fixed

- Search result cache: a book's change is now recorded after the reconciler writes its new document to the index (new core `index.Spec.Applied` hook), not when it loads the document. Before, a search answered in the gap between load and write read the old document and was stamped current, so it could keep serving a renamed book under its old title.
- Test helpers that drain the books index (`searchindextest`, `coretest.IndexEngine`) now call the new `Settle`, which repeats reconcile passes until none yields its 10 s budget. A single pass could stop partway on a loaded CI runner (10,240 of 10,300 documents), which made the playlist snapshot and search cache tests fail intermittently on main after the F7-09 flip.
