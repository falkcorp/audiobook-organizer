### Security

- The shared symbolic-link resolver (used by the allow-list check and the protected-folder guards) now refuses a `..` that follows something that is not a folder in the target of a dangling link, as well as one that follows a component that does not exist. The kernel refuses to open such a path, so there is no honest place to put it; the guards fail closed on it instead of judging a guessed location. The documentation of `ResolveExistingPrefix` now says its result is for reaching a verdict and is never the path to open or move.
