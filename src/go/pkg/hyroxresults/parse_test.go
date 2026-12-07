package hyroxresults

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func hasGroup(gs []Group, season, name string) bool {
	for _, g := range gs {
		if g.Season == season && g.Name == name {
			return true
		}
	}
	return false
}

func TestParseGroups(t *testing.T) {
	g9 := ParseGroups(fixture(t, "season9_index.html"), "season-9")
	if !hasGroup(g9, "season-9", "2026 London Excel") {
		t.Errorf("season 9 groups missing 2026 London Excel: %v", g9)
	}
	g8 := ParseGroups(fixture(t, "season8_index.html"), "season-8")
	for _, n := range []string{"2026 London Olympia", "2025 London Excel"} {
		if !hasGroup(g8, "season-8", n) {
			t.Errorf("season 8 groups missing %q", n)
		}
	}
}

func TestParseDivisions(t *testing.T) {
	ds, err := ParseDivisions(fixture(t, "divisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	has := func(d Division) bool {
		for _, x := range ds {
			if x == d {
				return true
			}
		}
		return false
	}
	if !has(Division{"H_LR3MS4JI1967", "HYROX - Thursday"}) || !has(Division{"HD_LR3MS4JI1967", "HYROX DOUBLES - Thursday"}) {
		t.Errorf("divisions missing expected entries: %v", ds)
	}
	if _, err := ParseDivisions([]byte("nope")); err == nil {
		t.Error("expected error for bad json")
	}
}

func TestParseSearch(t *testing.T) {
	hits := ParseSearch(fixture(t, "list_search.html"))
	if len(hits) != 1 {
		t.Fatalf("hits = %v", hits)
	}
	if hits[0].IDP != "LR3MS4JI5E0B8D" || hits[0].Name != "King, James (GBR)" || hits[0].Event != "H_LR3MS4JI1967" {
		t.Errorf("hit = %+v", hits[0])
	}
	if n := len(ParseSearch(fixture(t, "list_search_empty.html"))); n != 0 {
		t.Errorf("empty fixture gave %d hits", n)
	}
}

func ms(m, s int) time.Duration { return time.Duration(m)*time.Minute + time.Duration(s)*time.Second }

func TestParseDetail(t *testing.T) {
	r, err := ParseDetail(fixture(t, "detail.html"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Athlete != "King, James (GBR)" || r.Bib != "93004" || r.AgeGroup != "30-34" ||
		r.Race != "2026 London Excel" || r.Division != "HYROX - Thursday" {
		t.Errorf("identity = %+v", r)
	}
	if r.Total != time.Hour+ms(26, 8) || r.OverallRank != 765 || r.AgeGroupRank != 184 || r.Roxzone != ms(14, 48) {
		t.Errorf("headline = %v %d %d %v", r.Total, r.OverallRank, r.AgeGroupRank, r.Roxzone)
	}
	runs := [8]time.Duration{ms(3, 16), ms(3, 46), ms(3, 53), ms(3, 59), ms(3, 55), ms(3, 44), ms(3, 55), ms(5, 38)}
	sts := [8]time.Duration{ms(4, 48), ms(3, 39), ms(4, 31), ms(5, 54), ms(5, 6), ms(1, 40), ms(4, 30), ms(9, 14)}
	if r.Runs != runs {
		t.Errorf("runs = %v", r.Runs)
	}
	if r.Stations != sts {
		t.Errorf("stations = %v", r.Stations)
	}
	if want := 9*time.Hour + 30*time.Minute + 26*time.Second; r.StartClock != want {
		t.Errorf("StartClock = %v want %v", r.StartClock, want)
	}
	if len(r.Mats) == 0 || r.Mats[0] != (Mat{"Rox In", ms(3, 16)}) {
		t.Errorf("first mat = %v", r.Mats)
	}
	last := r.Mats[len(r.Mats)-1]
	if last != (Mat{"Total", time.Hour + ms(26, 8)}) {
		t.Errorf("last mat = %v", last)
	}
	var wb Mat
	for _, m := range r.Mats {
		if m.Label == "Wall Balls In" {
			wb = m
		}
	}
	if wb.At != time.Hour+ms(16, 55) {
		t.Errorf("Wall Balls In = %v", wb)
	}
}

func TestParseDetailRejectsBrokenLayout(t *testing.T) {
	src := string(fixture(t, "detail.html"))

	noReplay := strings.Replace(src, `id="detail-box-splits"`, `id="x"`, 1)
	noReplay = strings.ReplaceAll(noReplay, "Race replay", "Replay")
	if _, err := ParseDetail([]byte(noReplay)); !errors.Is(err, ErrUnparseable) {
		t.Errorf("no replay: err = %v", err)
	}
	// Table genuinely removed.
	i := strings.Index(src, `<div class="detail-box  box-other`)
	j := strings.Index(src, `id="detail-box-splits"`)
	if i < 0 || j < 0 {
		t.Fatal("fixture layout")
	}
	k := strings.Index(src[j:], "</table>")
	cut := src[:j] + src[j+k:]
	if _, err := ParseDetail([]byte(cut)); !errors.Is(err, ErrUnparseable) {
		t.Errorf("replay table removed: err = %v", err)
	}

	noWB := strings.ReplaceAll(src, ">Wall Balls<", ">Something Else<")
	if _, err := ParseDetail([]byte(noWB)); !errors.Is(err, ErrUnparseable) {
		t.Errorf("no wall balls: err = %v", err)
	}
	if _, err := ParseDetail([]byte("<html></html>")); !errors.Is(err, ErrUnparseable) {
		t.Errorf("garbage: err = %v", err)
	}
}

// A missed chip read shows as "–" in the replay: that mat is simply absent, the result
// still parses (the tagger then drops the offsets), while the summary table and the
// replay's Total stay strict.
func TestParseDetailSkipsMissedReplayReads(t *testing.T) {
	src := string(fixture(t, "detail.html"))
	full, err := ParseDetail([]byte(src))
	if err != nil {
		t.Fatal(err)
	}

	missed := strings.Replace(src, `<td class="time_day">09:49:44</td>
<td class="time">00:19:19</td>`, `<td class="time_day">–</td>
<td class="time">–</td>`, 1)
	if missed == src {
		t.Fatal("fixture layout")
	}
	r, err := ParseDetail([]byte(missed))
	if err != nil {
		t.Fatalf("missed Rox Out read: err = %v", err)
	}
	if len(r.Mats) != len(full.Mats)-1 || r.Total != full.Total || r.Runs != full.Runs || r.Stations != full.Stations {
		t.Errorf("mats %d (want %d), total %v", len(r.Mats), len(full.Mats)-1, r.Total)
	}
	for _, m := range r.Mats {
		if m.At == ms(19, 19) {
			t.Errorf("missed mat kept: %v", m)
		}
	}
	if r.StartClock != full.StartClock {
		t.Errorf("start clock %v, want %v", r.StartClock, full.StartClock)
	}

	// The first read (Rox In) missed: the gun still comes from the next mat.
	noFirst := strings.Replace(src, `<td class="time_day">09:33:42</td>
<td class="time">00:03:16</td>`, `<td class="time_day">–</td>
<td class="time">–</td>`, 1)
	if noFirst == src {
		t.Fatal("fixture layout (Rox In)")
	}
	r, err = ParseDetail([]byte(noFirst))
	if err != nil {
		t.Fatalf("missed first read: err = %v", err)
	}
	if r.StartClock != full.StartClock {
		t.Errorf("start clock %v, want %v", r.StartClock, full.StartClock)
	}

	// The replay's Total is still required.
	noTotal := strings.Replace(src, `<td class="time_day">10:56:34</td>
<td class="time">01:26:08</td>`, `<td class="time_day">–</td>
<td class="time">–</td>`, 1)
	if noTotal == src {
		t.Fatal("fixture layout (Total)")
	}
	if _, err := ParseDetail([]byte(noTotal)); !errors.Is(err, ErrUnparseable) {
		t.Errorf("no Total mat: err = %v", err)
	}
	// A summary segment shown as "–" still fails the page.
	noRun := strings.Replace(src, `>Running 3<`, `>Running 3 (missed)<`, 1)
	if _, err := ParseDetail([]byte(noRun)); !errors.Is(err, ErrUnparseable) {
		t.Errorf("summary run missing: err = %v", err)
	}
}
