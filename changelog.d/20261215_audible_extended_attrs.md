### Fixed

- Audible lookups now request the `product_extended_attrs` response group, which is the only group that returns `publisher_summary` (the full description). Without it Audible sends just the merchandising teaser, so descriptions kept coming back short even after the earlier fix. The description backfill and the ASIN backfill now write only Audible's full text and never fall back to the teaser.
