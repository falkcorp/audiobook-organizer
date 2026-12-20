// file: internal/wholebooks/calib_test.go
// guid: b9b757c2-56c4-462f-bf65-598e9de00dfc

package wholebooks

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"
)

// TestCalibration runs Detect over a census file of prod books and prints how
// its verdicts fall against the census's own labels. It is skipped unless
// WHOLEBOOKS_CALIB names the file: the census holds library contents and is
// never committed. One JSON object per line:
//
//	{"id":..., "primary":bool, "verdict":"several_books"|...,
//	 "files":[{"stem","title","album","dur" (seconds),"size"}]}
func TestCalibration(t *testing.T) {
	path := os.Getenv("WHOLEBOOKS_CALIB")
	if path == "" {
		t.Skip("WHOLEBOOKS_CALIB not set")
	}
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	type row struct {
		ID      string `json:"id"`
		Primary bool   `json:"primary"`
		Verdict string `json:"verdict"`
		Files   []struct {
			Stem  string  `json:"stem"`
			Title string  `json:"title"`
			Album string  `json:"album"`
			Dur   float64 `json:"dur"`
			Size  int64   `json:"size"`
		} `json:"files"`
	}
	type tally struct{ n, several, primary, primarySeveral int }
	byClass := map[string]*tally{}
	byReason := map[Reason]int{}
	verbose := os.Getenv("WHOLEBOOKS_CALIB_VERBOSE") != ""
	// WHOLEBOOKS_CALIB_PLAN names a file to write one JSON line per row Detect
	// flags: the row, the verdict and its groups (file indexes into "files").
	var plan *json.Encoder
	if p := os.Getenv("WHOLEBOOKS_CALIB_PLAN"); p != "" {
		pf, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer pf.Close()
		plan = json.NewEncoder(pf)
	}
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var r row
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		files := make([]File, len(r.Files))
		for i, x := range r.Files {
			files[i] = File{Name: x.Stem, Title: x.Title, Album: x.Album, DurationSec: int(x.Dur), Size: x.Size}
		}
		v := Detect(files)
		if plan != nil && v.Several {
			if err := plan.Encode(map[string]any{"id": r.ID, "primary": r.Primary, "label": r.Verdict,
				"books": v.Books, "reason": v.Reason, "groups": v.Groups}); err != nil {
				t.Fatal(err)
			}
		}
		tl := byClass[r.Verdict]
		if tl == nil {
			tl = &tally{}
			byClass[r.Verdict] = tl
		}
		tl.n++
		if r.Primary {
			tl.primary++
		}
		if v.Several {
			tl.several++
			byReason[v.Reason]++
			if r.Primary {
				tl.primarySeveral++
			}
		}
		if verbose && (v.Several != (r.Verdict == "several_books")) {
			fmt.Printf("%s %s several=%v %s books=%d\n", r.ID, r.Verdict, v.Several, v.Reason, v.Books)
			for _, x := range r.Files {
				fmt.Printf("    %s | %s | %s | %.2fh\n", x.Stem, x.Title, x.Album, x.Dur/3600)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	classes := make([]string, 0, len(byClass))
	for c := range byClass {
		classes = append(classes, c)
	}
	sort.Strings(classes)
	for _, c := range classes {
		tl := byClass[c]
		fmt.Printf("%-18s n=%4d several=%4d  (primary %d of %d)\n", c, tl.n, tl.several, tl.primarySeveral, tl.primary)
	}
	fmt.Println("reasons:", byReason)
}
