<!-- file: third_party/dhowden-tag/README.md -->
<!-- guid: 202e2996-faa0-413e-8770-98074257b8e6 -->

# dhowden/tag, with MP4 fixes

A copy of [dhowden/tag](https://github.com/dhowden/tag) at `3d75831295e8`
(2024-04-17, BSD, see `LICENSE`), used through the `replace` in the root
`go.mod`. The app reads the tags of every audio file with it.

**What changed**, all in `mp4.go`:

- A `----` tag the reader does not use (an owner it does not know, or no data)
  is skipped once. Upstream skips it twice, loses its place and returns whatever
  it had, without an error: title, author and cover could all be missing.
- A tag that is empty, or whose data type the reader does not know, is skipped. Upstream fails the
  whole file.
- A cover of data type 0 may be a JPEG, and any other tag of that type is
  skipped. Upstream knows only PNG there and fails the whole file.
- The description tags `desc` and `ldes` are read, under those names in `Raw()`.
  Upstream skips them. So are the narrator (`©nrt`), the publisher (`©pub`) and `asin`.
- `----` tags of the owner `com.pilabor.tone` (tone, Libation) are read where no
  other owner has a tag of that name. Upstream skips them.

`TestExtractMetadata_MP4TagsAfterOneItCannotUse` in `internal/metadata` fails if
the `replace` is lost.

**Left out:** the commands, the `mbz` package, the tests and their audio samples.

**Updating:** take the upstream files and make these changes again, unless
upstream has fixed them.
