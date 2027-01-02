// file: internal/tagger/keep_tags.go
// guid: 6da75b2e-ba50-4e88-a03c-00efedda5d2e

package tagger

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
)

// ErrTagsLost means a tag write took out tags it was not asked to change. The
// temporary copy is spoilt; the library file is as it was.
var ErrTagsLost = errors.New("the tag write removed other tags")

// WriteKeepingTags runs write, a TagLib write of tags to the temporary copy at
// path, and fails with ErrTagsLost when something tags does not name was there
// before and is not there after it: a tag, an ID3 frame of a kind TagLib does
// not show as one, or a value of an MP4 file's tag list. Every TagLib writer goes through it. tags is nil for a write
// that changes no text tag, such as a cover.
func WriteKeepingTags(path string, tags map[string][]string, write func() error) error {
	named := FoldTagKeys(tags)
	frames, err := audioutil.ID3Frames(path)
	if err != nil {
		return err
	}
	atoms, err := audioutil.MP4Tags(path)
	if err != nil {
		return err
	}
	// A copy that cannot be read is write's to refuse.
	before, readErr := readTags(path)
	if err := writePrepared(path, tags, write); err != nil || readErr != nil {
		return err
	}
	after, err := readTags(path)
	if err != nil {
		return fmt.Errorf("read the written copy: %w", err)
	}
	framesAfter, err := audioutil.ID3Frames(path)
	if err != nil {
		return err
	}
	atomsAfter, err := audioutil.MP4Tags(path)
	if err != nil {
		return err
	}
	lost := lostAtoms(named, atoms, atomsAfter)
	for key, values := range before {
		if _, asked := named[strings.ToUpper(key)]; !asked && holdsValue(key, values) && !holdsValue(key, after[key]) {
			lost = append(lost, key)
		}
	}
	for _, id := range frames {
		if !slices.Contains(framesAfter, id) && !namesFrame(named, id) {
			lost = append(lost, "ID3 "+id)
		}
	}
	if len(lost) > 0 {
		slices.Sort(lost)
		lost = slices.Compact(lost)
		return fmt.Errorf("%w: %s", ErrTagsLost, strings.Join(lost, ", "))
	}
	return nil
}

// lostAtoms names the MP4 tags, other than those in named, with a value in
// before that is not in after. TagLib shows one of two custom tags with the same
// name and drops the other when it saves, and drops atoms it does not know how
// to read; neither shows in the tags it lists (#6148).
func lostAtoms(named map[string][]string, before, after []audioutil.MP4Tag) []string {
	var lost []string
	for _, tag := range before {
		if _, asked := named[tag.Property]; asked {
			continue
		}
		if !slices.ContainsFunc(after, func(a audioutil.MP4Tag) bool {
			return a.Property == tag.Property && (tag.Value == "" || a.Value == "" || a.Value == tag.Value)
		}) {
			lost = append(lost, strings.ToValidUTF8(tag.Property, "\u00a9"))
		}
	}
	return lost
}

// writePrepared runs write on the copy at path, prepared for TagLib:
// UnifyTagNames, and audioutil.PrepareID3 with what it hides put back after.
func writePrepared(path string, tags map[string][]string, write func() error) error {
	if err := UnifyTagNames(path, tags); err != nil {
		return err
	}
	if err := audioutil.PrepareID3(path, namesPeople(tags)); err != nil {
		return err
	}
	// After a failed write too: another writer may be given the copy.
	return errors.Join(write(), audioutil.RestoreID3(path))
}

// namesPeople reports whether tags has a key TagLib keeps in an ID3 people list.
func namesPeople(tags map[string][]string) bool {
	for key := range tags {
		switch key = strings.ToUpper(key); key {
		case "ARRANGER", "ENGINEER", "PRODUCER", "DJMIXER", "MIXER":
			return true
		}
		if strings.HasPrefix(key, "PERFORMER:") {
			return true
		}
	}
	return false
}

// namesFrame reports whether a write of named may take out every id frame.
func namesFrame(named map[string][]string, id string) bool {
	switch id {
	case "TXXX", "WXXX", "USLT", "UFID": // one frame a key; the keys are compared
		return len(named) > 0
	case "TIPL", "TMCL":
		return namesPeople(named)
	}
	prop := audioutil.ID3FrameKey(id)
	for key := range named {
		if prop != "" && (key == prop || strings.HasPrefix(key, prop+":")) {
			return true
		}
	}
	return false
}

// holdsValue is whether values, of the tag key, say anything. A track, disc or
// year of only zeros does not: TagLib leaves such a track and year out.
func holdsValue(key string, values []string) bool {
	nothing := " \t\r\n\v\f"
	switch strings.ToUpper(key) {
	case "TRACKNUMBER", "DISCNUMBER", "DATE":
		nothing += "0/-"
	}
	return slices.ContainsFunc(values, func(v string) bool { return strings.Trim(v, nothing) != "" })
}
