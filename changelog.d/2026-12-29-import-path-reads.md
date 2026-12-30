### Changed

#### The import service reads only the checked path

`ImportFile` checked the requested path and then wrote it back into the request
and read it from there. It now reads the checked value directly, which also lets
CodeQL follow it. The file-name builder no longer adds to a map's size hint.
No behavior change.
