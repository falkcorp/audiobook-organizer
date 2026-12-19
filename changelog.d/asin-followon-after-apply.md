### Fixed

#### Books missing an ASIN are looked up again right after you apply metadata

After a metadata apply, books still missing an ASIN or ISBN are meant to be
looked up on Audible within a minute or so. Since the move to the new job
engine that lookup was refused every time ("actor not permitted"), so those
books waited for the nightly walk instead. The lookup now runs as its own job,
"Backfill ASINs and ISBNs for just-applied books", which the server is allowed
to start by itself. Starting it by hand still needs the settings permission.
