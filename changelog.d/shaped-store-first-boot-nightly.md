### Changed

- CI: the 30-minute `production-shaped-store` PR gate now runs only the generator's own cell. The full-size store's first boot is the tasks flip's one-time M4 migration, which no 30-minute job can hold. Nightly times it under a migration budget (ready within 75 minutes), and the prod-copy rehearsal that the deploy gate requires times it on real data.
