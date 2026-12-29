### Changed

- A metadata answer a provider has found is now kept instead of being fetched again after 180 days (`metadata_fetch_cache_ttl_days` defaults to 0, never expire), and a product found by its ASIN follows the same setting instead of a fixed 30 days. A changed title or author, and "Search again", still ask live, and "not found" answers keep their short per-provider life. A stored answer that lists only other books is still asked again after 180 days, so a book listed later is found. (issue 5925)
