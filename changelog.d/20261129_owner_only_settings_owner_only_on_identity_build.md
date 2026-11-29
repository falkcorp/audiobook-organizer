### Security

- Owner-only settings were writable by any admin on the new sign-in build; they are owner-only again, as before. The new sign-in build now tells the settings store whether an owner is set, and the server refuses to start if an app registers an owner-proof sign-in method without saying so.
