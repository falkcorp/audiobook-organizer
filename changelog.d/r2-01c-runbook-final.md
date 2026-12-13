### Documentation

- R2 cutover runbook: Path A (the production host) now deploys `main`'s tip through the infra-docs pipeline and its rehearsal gate instead of an RC tag, and Keep cuts the release from the deployed commit (owner rules of 2026-12-12: no RC tags, full releases only). Preconditions P1, P2 and P7 are recorded from rehearsal 1 of the F7-09 + F8-04b pair. The backup page's Download button closes gap 1, and the measured Path A boot time (READY in 37.5 s) closes gap 3 for Path A. The draft banner is gone.
- R2 executive summary added.

### Fixed

- `scripts/release/assemble_r2_notes.py` quotes the reworded 09 §9.2.6 auth-off sentence again: the real run had stopped at that phrase. A new test runs the assembler on the repository itself, so a spec edit that breaks a quote now fails CI.
