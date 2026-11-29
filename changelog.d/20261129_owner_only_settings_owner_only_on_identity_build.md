### Security

- Owner-only settings were writable by any admin on the new sign-in build; once an owner is set they are owner-only again, as before. The new sign-in build now works out whether an owner is set from its owner-proof sign-in method, and the server refuses to start if an app registers an owner-proof sign-in method that cannot say so.
- A sign-in provider's client secret is now owner-only on the new sign-in build's settings API, the same as on the legacy settings route: an admin who is not the owner can no longer set or clear one, and while no owner is set only the server's operator layers can.
- A legacy settings save that clears the owner setting together with a secret or another non-core setting is now refused (422, "clear the owner setting in a save of its own") before anything is written; a clear on its own still works for the owner. A failed later step of such a save could previously leave the owner cleared with no way to undo it.
