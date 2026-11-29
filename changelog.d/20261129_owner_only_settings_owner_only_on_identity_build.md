### Security

- Owner-only settings were writable by any admin on the new sign-in build; once an owner is set they are owner-only again, as before. The new sign-in build now works out whether an owner is set from its owner-proof sign-in method, and the server refuses to start if an app registers an owner-proof sign-in method that cannot say so.
