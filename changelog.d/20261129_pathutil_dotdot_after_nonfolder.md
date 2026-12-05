### Security

- A link-target resolution case in the shared path resolver, used by the allow-list check and the protected-folder guards, now fails closed: a target the kernel would refuse to open is refused by the guards instead of being judged at a guessed location.
