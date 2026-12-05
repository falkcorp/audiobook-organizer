### Security

- On the new sign-in build, owner-only settings were writable through the API before an owner existed. Now, while no owner is set, every caller is refused, an admin session and an API key alike, and those settings can be set only on the server (environment, file or flag), as before the new sign-in build. The refusal says so. Once an owner is set the rule is the same as before: only the owner. The server refuses to start if an app asks for this rule and has no owner-proof sign-in method to tell whether an owner is set.

### Fixed

- The older settings route on the new sign-in build now recognises the verified owner, who was refused on every owner-only setting there. The sign-in fields that are stored together with the identity-provider list are owner-only on that route, as they now are on the newer one. The one sign-in field that is not stored in that list, the redirect base URL, is its own setting and stays admin-level.
