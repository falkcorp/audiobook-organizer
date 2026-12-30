### Fixed

#### Both ways to deploy now install the same program

`make deploy` built with the native TagLib and Go 1.27.5; the release files used
TagLib as WebAssembly and Go 1.27.0. Both now build without CGO, with the
WebAssembly TagLib (faster in our measurements, and a fault in it can't crash the
app), the pinned Go version and the optional profiling listener. A test fails when
the two drift apart. `make build-linux` no longer needs a musl cross-compiler. (#6111)
