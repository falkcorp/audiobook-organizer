### Security

- The public repo no longer names the owner's Mac home paths, the prod and CI host names, the owner's personal domains or email. They are replaced with neutral placeholders (`/path/to/audiobook-organizer`, `/Users/owner`, `u0-host`, `books.example.com`, `owner@example.com`).
- New `scripts/check_private_info.py` guard, run by the pre-commit hook (`scripts/setup-git-hooks.sh`) and the `Private Info Guard` CI job, rejects those names, owner home paths and internal 172.16 addresses. The deny list is stored as salted hashes so the guard does not republish it.
- Dropped the 3.6 MB raw audit dump `docs/security/audit-2026-05-03/raw/code-scanning.json`.
