### Fixed

#### Use one live connection in the Library

Book changes, connection notifications and the shutdown overlay now share
the shell event stream. Startup also rejects a UI built for another application.
