### Fixed

#### Main's red jobs-writes oracle and split-readiness fold test

The jobs-writes SSA oracle no longer flags the operations registry's activity
mirror as an unclassified job write. Since R3-05b the mirror's drain starts on its
first Record, so the walk reached it; the reporter's own persistence is now exempt
there too, and an exempt call's implementations are not walked. The
split-readiness fold test now empties the real document's history before counting
rows, so the nightly job's real rows no longer break it.
