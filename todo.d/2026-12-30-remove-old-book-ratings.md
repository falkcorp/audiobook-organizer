- [ ] **Remove the old shared ratings from the book record.** Ratings belong to each person now
      (`UserBookState.Rating`). Once `maintenance.owner-ratings` has run on every server that had
      ratings, delete `Book.UserRating*`, `UpdateBookRating` in the store, the repair itself and the
      places that still copy the fields (`metafetch/service_apply.go`,
      `organizer/organized_copy_work_fields.go`, `chapter_groups_blockers.go`).
