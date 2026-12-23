### Added

- The review queue has a chip for each suggestion its folder groups carry, with a count, on desktop and phone, so one kind of decision can be worked through at a time. `GET /api/v1/review/items` takes `action`, and `GET /api/v1/review/count?by=action` adds the count per suggestion.
- The review queue shows its sections with their counts at the top; tapping one jumps to it.

### Changed

- What a decision in the review queue did now shows at the bottom of the window instead of at the top of the page, where it was out of sight.
