### Security

- The restore-after-failure route no longer mints an owner restore proof on trust: it repeats core's own judgement (core:admin, an interactive credential, the owner's assurance while an owner is configured) on the request's principal first, and sets Admin from the principal's real permissions. A scan-process batch may restore only a point taken by its own chain of parent runs.
