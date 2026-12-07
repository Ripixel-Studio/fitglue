// Package hyroxresults parses pages from the official Hyrox results site
// (results.hyrox.com, a Mikatiming deployment). It only turns saved HTML/JSON
// into typed values; fetching is layered on top elsewhere.
package hyroxresults

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrUnparseable means the page did not have the layout we know. It is
// returned instead of a partly filled Result.
var ErrUnparseable = errors.New("hyroxresults: page layout not recognised")

// Group is one entry of the season's event_main_group select, e.g.
// {"season-9", "2026 London Excel"}.
type Group struct{ Season, Name string }

// Division is one event (race day / category) code, e.g.
// {"H_LR3MS4JI1967", "HYROX - Thursday"}.
type Division struct{ Code, Label string }

// Hit is one row of a name search.
type Hit struct{ IDP, Event, Name string }

// Mat is a timing mat crossing; At is the offset from the race start.
type Mat struct {
	Label string
	At    time.Duration
}

// Result is one athlete's official result.
type Result struct {
	Athlete, Bib, AgeGroup, Race, Division string
	Total                                  time.Duration
	OverallRank, AgeGroupRank              int
	Runs                                   [8]time.Duration
	// Stations are in race order: skierg, sled push, sled pull, burpee broad
	// jump, row, farmers carry, sandbag lunges, wall balls.
	Stations   [8]time.Duration
	Roxzone    time.Duration
	StartClock time.Duration // time of day of the gun
	Mats       []Mat
	// URL is left empty by ParseDetail; the caller that fetched the page fills it.
	URL string
}

var (
	reGroupSelect = regexp.MustCompile(`(?s)<select[^>]*name="event_main_group"[^>]*>(.*?)</select>`)
	reOption      = regexp.MustCompile(`<option[^>]*value="([^"]*)"`)
	reSearchLink  = regexp.MustCompile(`list-field type-fullname"><a href="([^"]*)">([^<]*)</a>`)
	reTag         = regexp.MustCompile(`(?s)<[^>]*>`)
	reScript      = regexp.MustCompile(`(?s)<script.*?</script>`)
	reRow         = regexp.MustCompile(`(?s)<tr[^>]*>\s*<th[^>]*>(.*?)</th>(.*?)</tr>`)
	reCell        = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	reSpace       = regexp.MustCompile(`\s+`)
)

func text(s string) string {
	return strings.TrimSpace(reSpace.ReplaceAllString(html.UnescapeString(reTag.ReplaceAllString(s, "")), " "))
}

// ParseGroups returns the races listed in a season index page.
func ParseGroups(seasonIndexHTML []byte, season string) []Group {
	m := reGroupSelect.FindSubmatch(seasonIndexHTML)
	if m == nil {
		return nil
	}
	var out []Group
	for _, o := range reOption.FindAllSubmatch(m[1], -1) {
		if name := strings.TrimSpace(html.UnescapeString(string(o[1]))); name != "" {
			out = append(out, Group{Season: season, Name: name})
		}
	}
	return out
}

// ParseDivisions reads branches.lists.fields.event.data[].v from the ajax JSON.
func ParseDivisions(ajaxJSON []byte) ([]Division, error) {
	var doc struct {
		Branches struct {
			Lists struct {
				Fields struct {
					Event struct {
						Data []struct {
							V []string `json:"v"`
						} `json:"data"`
					} `json:"event"`
				} `json:"fields"`
			} `json:"lists"`
		} `json:"branches"`
	}
	if err := json.Unmarshal(ajaxJSON, &doc); err != nil {
		return nil, fmt.Errorf("hyroxresults: divisions json: %w", err)
	}
	var out []Division
	for _, d := range doc.Branches.Lists.Fields.Event.Data {
		if len(d.V) >= 2 {
			out = append(out, Division{Code: d.V[0], Label: d.V[1]})
		}
	}
	return out, nil
}

// ParseSearch returns the athletes on a list-search page (none when empty).
func ParseSearch(listHTML []byte) []Hit {
	var out []Hit
	for _, m := range reSearchLink.FindAllSubmatch(listHTML, -1) {
		href := html.UnescapeString(string(m[1]))
		q := href
		if i := strings.Index(href, "?"); i >= 0 {
			q = href[i+1:]
		}
		vals := map[string]string{}
		for _, kv := range strings.Split(q, "&") {
			k, v, _ := strings.Cut(kv, "=")
			vals[k] = v
		}
		if vals["idp"] == "" {
			continue
		}
		out = append(out, Hit{IDP: vals["idp"], Event: vals["event"], Name: text(string(m[2]))})
	}
	return out
}

// parseClock parses HH:MM:SS, H:MM:SS or MM:SS.
func parseClock(s string) (time.Duration, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var n [3]int
	off := 3 - len(parts)
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return 0, false
		}
		n[off+i] = v
	}
	return time.Duration(n[0])*time.Hour + time.Duration(n[1])*time.Minute + time.Duration(n[2])*time.Second, true
}

var stationSuffix = [8]string{"SkiErg", "Sled Push", "Sled Pull", "Burpee Broad Jump", "Row", "Farmers Carry", "Sandbag Lunges", "Wall Balls"}

var reRunning = regexp.MustCompile(`^Running ([1-8])$`)

// ParseDetail parses an athlete detail page. All 16 segments, the total and
// the race replay (ending at the Total mat) are required, else ErrUnparseable;
// a replay row with a missed read is skipped.
func ParseDetail(detailHTML []byte) (*Result, error) {
	page := reScript.ReplaceAllString(string(detailHTML), "")
	summary, replay := page, ""
	if i := strings.Index(page, `id="detail-box-splits"`); i >= 0 {
		summary, replay = page[:i], page[i:]
	}

	r := &Result{}
	var seen [16]bool
	var haveTotal, haveRox, haveOverall, haveAG bool
	for _, m := range reRow.FindAllStringSubmatch(summary, -1) {
		label := text(m[1])
		c := reCell.FindStringSubmatch(m[2])
		if c == nil {
			continue
		}
		val := text(c[1])
		switch label {
		case "Athlete":
			r.Athlete = val
		case "Bib Number":
			r.Bib = val
		case "Age Group":
			r.AgeGroup = val
		case "Race":
			r.Race = val
		case "Division":
			r.Division = val
		case "Rank (M/W)":
			n, err := strconv.Atoi(val)
			if err == nil {
				r.OverallRank, haveOverall = n, true
			}
		case "Rank (AG)":
			n, err := strconv.Atoi(val)
			if err == nil {
				r.AgeGroupRank, haveAG = n, true
			}
		case "Overall Time":
			if d, ok := parseClock(val); ok && d > 0 {
				r.Total, haveTotal = d, true
			}
		case "Roxzone Time":
			if d, ok := parseClock(val); ok && d > 0 {
				r.Roxzone, haveRox = d, true
			}
		default:
			if rm := reRunning.FindStringSubmatch(label); rm != nil {
				i := int(rm[1][0] - '1')
				if d, ok := parseClock(val); ok && d > 0 && !seen[i] {
					r.Runs[i], seen[i] = d, true
				}
				continue
			}
			for i, suf := range stationSuffix {
				if label == suf || strings.HasSuffix(label, " "+suf) {
					if d, ok := parseClock(val); ok && d > 0 && !seen[8+i] {
						r.Stations[i], seen[8+i] = d, true
					}
					break
				}
			}
		}
	}
	for _, ok := range seen {
		if !ok {
			return nil, ErrUnparseable
		}
	}
	if !haveTotal || !haveRox || !haveOverall || !haveAG || r.Athlete == "" || r.Bib == "" || r.Race == "" || r.Division == "" {
		return nil, ErrUnparseable
	}

	// Race replay: Split | Time Of Day | Time | Diff. A missed chip read shows "–": that
	// mat is simply absent (the tagger then gives no offsets). The gun's time of day is
	// the first fully-read mat's time of day less its offset; a "Rox In" first must sit
	// at Run 1's end.
	var gun time.Duration
	haveGun := false
	for _, m := range reRow.FindAllStringSubmatch(replay, -1) {
		cells := reCell.FindAllStringSubmatch(m[2], -1)
		if len(cells) < 2 {
			continue
		}
		at, ok := parseClock(text(cells[1][1]))
		if !ok {
			continue
		}
		label := text(m[1])
		if len(r.Mats) == 0 && label == "Rox In" && at != r.Runs[0] {
			return nil, ErrUnparseable
		}
		if day, ok := parseClock(text(cells[0][1])); ok && !haveGun {
			gun, haveGun = day-at, true
		}
		r.Mats = append(r.Mats, Mat{Label: label, At: at})
	}
	if n := len(r.Mats); n < 2 || !haveGun || r.Mats[n-1].Label != "Total" || r.Mats[n-1].At != r.Total {
		return nil, ErrUnparseable
	}
	r.StartClock = gun
	return r, nil
}
