package hyroxresults

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type srvOpts struct {
	search string // fixture name for search
	status int    // if set, search returns this status
	reqs   *int32
}

// newServer serves the fixtures under both /season-9/ and /season-8/.
func newServer(t *testing.T, o srvOpts) *httptest.Server {
	t.Helper()
	if o.search == "" {
		o.search = "list_search.html"
	}
	s9, s8 := fixture(t, "season9_index.html"), fixture(t, "season8_index.html")
	div, search, detail := fixture(t, "divisions.json"), fixture(t, o.search), fixture(t, "detail.html")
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
