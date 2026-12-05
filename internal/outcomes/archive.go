// file: internal/outcomes/archive.go
// version: 1.0.1
// guid: 2c7e4b91-5d08-4e3f-9a16-b3f0d8a1c457
// last-edited: 2026-11-29

package outcomes

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"
)

// ArchivePrefix is the key family of the archive records, one per book and
// stage: outcomearchive:<book>:<stage>. It is a separate family from
// KeyPrefix on purpose (no "outcome:" scan ever sees it).
const ArchivePrefix = "outcomearchive:"

func archiveKey(book string, st Stage) []byte {
	return []byte(fmt.Sprintf("%s%s:%s", ArchivePrefix, book, st))
}

// ArchiveSummary is the archive record's header: everything the stats and the
// History view need without decoding the entries.
type ArchiveSummary struct {
	Count    int            `json:"count"`
	First    time.Time      `json:"first"`
	Last     time.Time      `json:"last"`
	ByReason map[Reason]int `json:"by_reason"`
}

// Record layout: magic "OA1", uvarint header length, header JSON
// (ArchiveSummary), then gzip of one JSON line per entry (archiveItem).
var archiveMagic = []byte("OA1")

// archiveItem is an entry as archived: the book and stage are in the key, the
// result is always "failed" (only failure rows are folded), and the id is the
// recent row's key suffix, which makes a fold idempotent.
type archiveItem struct {
	ID     string `json:"i"`
	At     int64  `json:"t"` // unix nanoseconds
	Reason Reason `json:"r"`
	OpID   string `json:"o,omitempty"`
	Detail string `json:"d,omitempty"`
	FileID string `json:"f,omitempty"`
}

func encodeArchive(items []archiveItem) ([]byte, ArchiveSummary, error) {
	sort.SliceStable(items, func(i, j int) bool { return items[i].At > items[j].At })
	sum := ArchiveSummary{Count: len(items), ByReason: map[Reason]int{}}
	for i, it := range items {
		t := time.Unix(0, it.At).UTC()
		if i == 0 || t.After(sum.Last) {
			sum.Last = t
		}
		if i == 0 || t.Before(sum.First) {
			sum.First = t
		}
		sum.ByReason[it.Reason]++
	}
	hdr, err := json.Marshal(sum)
	if err != nil {
		return nil, sum, err
	}
	var buf bytes.Buffer
	buf.Write(archiveMagic)
	var lenBuf [binary.MaxVarintLen64]byte
	buf.Write(lenBuf[:binary.PutUvarint(lenBuf[:], uint64(len(hdr)))])
	buf.Write(hdr)
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, sum, err
	}
	enc := json.NewEncoder(zw)
	for _, it := range items {
		if err := enc.Encode(it); err != nil {
			return nil, sum, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, sum, err
	}
	return buf.Bytes(), sum, nil
}

var errBadArchive = errors.New("outcomes: unreadable archive record")

func splitArchive(data []byte) (hdr, payload []byte, err error) {
	if !bytes.HasPrefix(data, archiveMagic) {
		return nil, nil, errBadArchive
	}
	rest := data[len(archiveMagic):]
	n, w := binary.Uvarint(rest)
	if w <= 0 || uint64(len(rest)-w) < n {
		return nil, nil, errBadArchive
	}
	return rest[w : w+int(n)], rest[w+int(n):], nil
}

// decodeArchiveSummary reads only the header.
func decodeArchiveSummary(data []byte) (ArchiveSummary, error) {
	hdr, _, err := splitArchive(data)
	if err != nil {
		return ArchiveSummary{}, err
	}
	var s ArchiveSummary
	if err := json.Unmarshal(hdr, &s); err != nil {
		return ArchiveSummary{}, fmt.Errorf("%w: %v", errBadArchive, err)
	}
	return s, nil
}

func decodeArchiveItems(data []byte) ([]archiveItem, error) {
	_, payload, err := splitArchive(data)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadArchive, err)
	}
	out, derr := decodeItems(zr)
	// A checksum failure surfaces from the reads in decodeItems instead of EOF;
	// Close reports a truncated stream the decoder missed.
	if cerr := zr.Close(); derr == nil && cerr != nil {
		derr = cerr
	}
	if derr != nil {
		return nil, fmt.Errorf("%w: %v", errBadArchive, derr)
	}
	return out, nil
}

// decodeItems reads concatenated JSON items until EOF.
func decodeItems(r io.Reader) ([]archiveItem, error) {
	var out []archiveItem
	dec := json.NewDecoder(bufio.NewReader(r))
	for {
		var it archiveItem
		if err := dec.Decode(&it); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		out = append(out, it)
	}
}
