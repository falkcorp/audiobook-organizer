### Security

- The activity log remembers that an old operation's record is gone only for daily digest pages. Requests for a single operation, and live rows, now always check its permission records instead of trusting what a digest page found.
