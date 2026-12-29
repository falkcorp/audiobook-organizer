### Removed

- The database code for the old job system's records (`opv2:` and `opv3:`), about 14,500 lines. The records moved to core in v0.233.0. As before, a store that has not been through v0.233.0 is refused at start with a message.
- The start-up step that compared the two old copies of those records, and the `opsv2_timeline_index_trusted` metric, which described an index nothing reads.
