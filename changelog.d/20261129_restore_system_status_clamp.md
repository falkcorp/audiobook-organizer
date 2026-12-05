### Security

#### core/auth: account-status validation after a restore is keyed on the system account's ID

The identity restore hook, the boot writes, first-admin setup and the auth status route decided which
account was the built-in system account by its status rather than by its ID,
so the restore-time account checks did not cover every account. The system
status is now valid for the system account alone, and every exemption is keyed
on its ID. On a restore with no journal coverage, any other account restored
in that status, and any restored account the pre-swap store does not hold, is
disabled and needs a password reset, journaled. The restore hook and every
boot put the system account back to the system status with no password, and
first-admin setup and the auth status route count every other account as a
user, whatever its status.
Restores with journal coverage keep their existing rules, which now apply to
every account other than the system account.
