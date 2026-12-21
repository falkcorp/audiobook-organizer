### Documentation

- The API reference now shows how to start the credit census and credits backfill
  on the current build: the preview or live mode goes in the start request
  (`"mode": "live"`), not in `params` (`apply: true` is refused).
- New task files for the books that keep author book lists on the slow path:
  combined author names and books whose main author disagrees with their credits.
