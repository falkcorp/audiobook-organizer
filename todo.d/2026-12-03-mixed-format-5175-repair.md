- [ ] **Mixed-format books from #5175: build the repair.** A scan between the
      #5175 deploy and the #5191 fix could fold an album's untagged files into
      one book across formats (13 books at the 2026-12-03 prod count, all
      pre-existing books that were modified, none newly created). After #5191 they
      regroup into two groups and hit the single-owner refusal ("part of a larger
      book that owns other files too") and freeze. Design, including the
      preview, 20-book sample, apply sequence and the never-delete-rows rule, is
      in docs/plans/2026-12-03-mixed-format-5175-repair-design.md. Not
      implemented.
