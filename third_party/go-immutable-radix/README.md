<!-- file: third_party/go-immutable-radix/README.md -->
<!-- guid: bc7a09e9-7436-4b26-91d0-6f0c22114865 -->

# go-immutable-radix, without watch channels

A copy of [hashicorp/go-immutable-radix](https://github.com/hashicorp/go-immutable-radix)
v1.3.1 (MPL-2.0, see `LICENSE`), used by `github.com/hashicorp/go-memdb` through
the `replace` in the root `go.mod`. go-memdb holds the in-memory copy of the
library (`internal/books/store/memdb_*.go`).

**What changed:** upstream allocates two 96-byte channels for every stored key,
one on the tree node and one on the leaf, so a reader can wait for a key to
change. Nothing in this repository waits on them. The production library holds
several million index entries, so the unused channels took more than a gigabyte
and gave the garbage collector millions of extra objects to mark. This copy
removes them.

**API:** the same. `TrackMutate` and `Notify` do nothing. `GetWatch` and
`SeekPrefixWatch` return a nil channel, which never fires. Do not use go-memdb's
`WatchCh`, `WatchSet` or `FirstWatch` here: they would block for ever.
`TestMemdbHasNoWatchChannels` in `internal/books/store` fails if the `replace`
is lost.

**Updating:** take the upstream files, remove `mutateCh` and everything that only
served it (`trackChannel`, `slowNotify`, `raw_iter.go`), and keep the upstream
tests other than `TestTrackMutate_*` and `TestReverseIterator_SeekPrefixWatch`.
This module is not in the Makefile's `GO_MODULE_DIRS` (CI only builds it), so run
`go -C third_party/go-immutable-radix test ./...` after any change.
