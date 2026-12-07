package hyroxresults

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type srvOpts struct {
	search     string // fixture name for search
	searchBody []byte // overrides search
	status     int    // if set, search returns this status
	reqs       *int32
	// shifts maps idp -> minutes added to the replay time of day; when set,
	// any idp in it is served (others 404).
	shifts map[string]int
}

// newServer serves the fixtures under both /season-9/ and /season-8/.
func newServer(t *testing.T, o srvOpts) *httptest.Server {
	t.Helper()
	if o.search == "" {
		o.search = "list_search.html"
	}
	s9, s8 := fixture(t, "season9_index.html"), fixture(t, "season8_index.html")
	div, search, detail := fixture(t, "divisions.json"), fixture(t, o.search), fixture(t, "detail.html")
	if o.searchBody != nil {
		search = o.searchBody
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.reqs != nil {
			atomic.AddInt32(o.reqs, 1)
		}
		if r.Header.Get("User-Agent") != "FitGlue-Hyrox-Results/1.0 (+https://fitglue.tech)" {
			t.Errorf("bad UA %q", r.Header.Get("User-Agent"))
		}
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/":
			w.Write([]byte(`<a href="/season-9/">9</a><a href="/season-8/">8</a>`))
		case r.URL.Path == "/season-9/" || r.URL.Path == "/season-8/":
			switch {
			case q.Get("func") == "getSearchFields":
				if q.Get("options[b][lists][event_main_group]") == "" {
					t.Errorf("no group in divisions request: %s", r.URL)
				}
				w.Write(div)
			case q.Get("content") == "detail":
				if o.shifts != nil {
					h, ok := o.shifts[q.Get("idp")]
					if !ok {
						http.NotFound(w, r)
						return
					}
					w.Write(shiftDay(detail, h))
					return
				}
				if q.Get("idp") != "LR3MS4JI5E0B8D" {
					t.Errorf("idp %q", q.Get("idp"))
				}
				w.Write(detail)
			case q.Get("pid") == "list":
				if o.status != 0 {
					w.WriteHeader(o.status)
					return
				}
				w.Write(search)
			case r.URL.Path == "/season-9/":
				w.Write(s9)
			default:
				w.Write(s8)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

var reTimeDay = regexp.MustCompile(`(<td class="time_day">)(\d\d):(\d\d)(:\d\d)`)

// shiftDay moves every replay time of day by m minutes (so StartClock moves too).
func shiftDay(b []byte, m int) []byte {
	return reTimeDay.ReplaceAllFunc(b, func(x []byte) []byte {
		p := reTimeDay.FindSubmatch(x)
		mins := ((int(p[2][0]-'0')*10+int(p[2][1]-'0'))*60 + int(p[3][0]-'0')*10 + int(p[3][1]-'0') + m + 1440) % 1440
		return []byte(fmt.Sprintf("%s%02d:%02d%s", p[1], mins/60, mins%60, p[4]))
	})
}

// multiSearch duplicates the one hit into n King, James rows (idps A0.., first is the real one).
func multiSearch(t *testing.T, idps []string) []byte {
	t.Helper()
	b := string(fixture(t, "list_search.html"))
	re := regexp.MustCompile(`<h4 class=" list-field type-fullname"><a href="[^"]*idp=LR3MS4JI5E0B8D[^"]*">[^<]*</a></h4>`)
	m := re.FindString(b)
	if m == "" {
		t.Fatal("no hit anchor")
	}
	var all string
	for _, id := range idps {
		all += strings.ReplaceAll(m, "LR3MS4JI5E0B8D", id)
	}
	return []byte(strings.Replace(b, m, all, 1))
}

func baseQuery() Query {
	return Query{
		Date:  time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		Venue: "London ExCEL", DivisionPrefix: "H_", Surname: "King", Firstname: "James",
		ActivityStart: time.Date(2026, 12, 3, 9, 30, 24, 0, time.UTC),
	}
}

func TestFindExcel(t *testing.T) {
	var n int32
	srv := newServer(t, srvOpts{reqs: &n})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	r, err := c.Find(context.Background(), baseQuery())
	if err != nil {
		t.Fatal(err)
	}
	if r.Total != 86*time.Minute+8*time.Second || r.OverallRank != 765 || r.Bib != "93004" {
		t.Fatalf("result %+v", r)
	}
	if !strings.HasPrefix(r.URL, srv.URL+"/season-9/?content=detail&idp=LR3MS4JI5E0B8D&event=H_LR3MS4JI1967") {
		t.Fatalf("url %q", r.URL)
	}
	if n > 6 {
		t.Fatalf("%d requests", n)
	}
}

func TestFindNotPosted(t *testing.T) {
	srv := newServer(t, srvOpts{search: "list_search_empty.html"})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	if _, err := c.Find(context.Background(), baseQuery()); !errors.Is(err, ErrNotPosted) {
		t.Fatalf("err %v", err)
	}
}

func TestFindStartTooFar(t *testing.T) {
	srv := newServer(t, srvOpts{})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	q := baseQuery()
	q.ActivityStart = time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	if _, err := c.Find(context.Background(), q); !errors.Is(err, ErrNotPosted) {
		t.Fatalf("err %v", err)
	}
}

func TestFindSeasonBoundary(t *testing.T) {
	srv := newServer(t, srvOpts{})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	q := baseQuery()
	q.Date = time.Date(2025, 12, 4, 0, 0, 0, 0, time.UTC) // a Thursday
	q.ActivityStart = time.Date(2025, 12, 4, 9, 30, 24, 0, time.UTC)
	r, err := c.Find(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.URL, "/season-8/") {
		t.Fatalf("url %q", r.URL)
	}
}

func TestFindNoVenue(t *testing.T) {
	srv := newServer(t, srvOpts{})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	q := baseQuery()
	q.Venue = "Atlantis"
	if _, err := c.Find(context.Background(), q); !errors.Is(err, ErrNotPosted) {
		t.Fatalf("err %v", err)
	}
}

func TestFindServerErrorIsNotNotPosted(t *testing.T) {
	srv := newServer(t, srvOpts{status: 503})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	_, err := c.Find(context.Background(), baseQuery())
	if err == nil || errors.Is(err, ErrNotPosted) {
		t.Fatalf("err %v", err)
	}
}

func TestFind404SearchIsNotPosted(t *testing.T) {
	srv := newServer(t, srvOpts{status: 404})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	if _, err := c.Find(context.Background(), baseQuery()); !errors.Is(err, ErrNotPosted) {
		t.Fatalf("err %v", err)
	}
}

func TestPickDivision(t *testing.T) {
	divs := []Division{
		{"HD_X1", "HYROX DOUBLES - Thursday"}, {"HA_X1", "HYROX ADAPTIVE - Thursday"},
		{"H_X2", "HYROX - Friday"}, {"H_X1", "HYROX - Thursday"},
	}
	got := matchDivisions(divs, "H_", time.Thursday)
	if len(got) != 1 || got[0].Code != "H_X1" {
		t.Fatalf("%v", got)
	}
}

func TestFindAmbiguousNamePicksClosestStart(t *testing.T) {
	// Four "King, James" hits; only the first three are fetched. A starts
	// 2 h late, B 10 min late, C 2 min late (closest), D would be exact but is
	// past the detail cap.
	body := multiSearch(t, []string{"A", "B", "C", "D"})
	var n int32
	srv := newServer(t, srvOpts{searchBody: body, reqs: &n, shifts: map[string]int{"A": 120, "B": 10, "C": 2, "D": 0}})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	r, err := c.Find(context.Background(), baseQuery())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.URL, "idp=C") {
		t.Fatalf("want closest hit C, got %q", r.URL)
	}
	if n != 7 {
		t.Fatalf("%d requests, want 7 (base, index, divisions, search, 3 details)", n)
	}
}

func TestFindAmbiguousNameNoneWithin15(t *testing.T) {
	body := multiSearch(t, []string{"A", "B", "C"})
	var n int32
	srv := newServer(t, srvOpts{searchBody: body, reqs: &n, shifts: map[string]int{"A": 120, "B": -120, "C": 20}})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	if _, err := c.Find(context.Background(), baseQuery()); !errors.Is(err, ErrNotPosted) {
		t.Fatalf("err %v", err)
	}
	if n > 7 {
		t.Fatalf("%d requests", n)
	}
}

// F6: a calendar venue with extra words still finds its group, every word of the
// group's venue being among the calendar's; the Youngstars and EMEA groups never win.
func TestMatchGroupVenueWords(t *testing.T) {
	groups := []Group{
		{Name: "2026 London Excel - Youngstars"},
		{Name: "2026 EMEA London Olympia"},
		{Name: "2026 London Olympia - Youngstars"},
		{Name: "2026 London Olympia"},
		{Name: "2026 London Excel"},
		{Name: "2025 London Excel"},
		{Name: "2026 Birmingham"},
	}
	for venue, want := range map[string]string{
		"London ExCEL":               "2026 London Excel",
		"London ExCEL 2026":          "2026 London Excel",
		"London ExCEL Arena":         "2026 London Excel",
		"london olympia":             "2026 London Olympia",
		"Birmingham NEC":             "2026 Birmingham",
		"London Excel Youngstars":    "2026 London Excel",
		"EMEA Championships Olympia": "",
		"London":                     "",
		"":                           "",
	} {
		g, ok := matchGroup(groups, 2026, venue)
		if got := map[bool]string{true: g.Name, false: ""}[ok]; got != want {
			t.Errorf("matchGroup(%q) = %q, want %q", venue, got, want)
		}
	}
}

func TestFindExcelWithExtraCalendarWords(t *testing.T) {
	srv := newServer(t, srvOpts{})
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL}
	q := baseQuery()
	q.Venue = "London ExCEL Arena"
	if r, err := c.Find(context.Background(), q); err != nil || r.OverallRank != 765 {
		t.Fatalf("Find: %v %+v", err, r)
	}
}
