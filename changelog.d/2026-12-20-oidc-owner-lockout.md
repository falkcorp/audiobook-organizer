### Fixed

- Since "one account per address" (#5507), an invited admin who typed the owner's e-mail into their own profile first locked the real owner out of Access sign-in: the verified sign-in was refused because admins and password accounts kept an unverified address. A trusted provider's verified sign-in now takes the address back from every account that only typed it in (audited as `core.identity.displace`); nothing of the holder's passes to the new account. An untrusted provider is still refused.
