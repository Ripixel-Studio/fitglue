// Package resultstest serves the results-site fixtures (pkg/hyroxresults/testdata, the
// real pages of 3 Dec 2026) from an httptest server, for packages that drive
// hyroxresults.Client.Find in their tests. Never the real site.
package resultstest

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
)

// Options shape the fixture server's answers.
type Options struct {
	// Posted false answers the name search with no hits (the result is not up yet).
	Posted bool
	// SearchStatus, when set, answers the name search with this HTTP status (e.g. 503).
	SearchStatus int
}

// Server is a running fixture server.
type Server struct {
	*httptest.Server
	reqs int32
}

// Requests is how many requests the server has answered.
func (s *Server) Requests() int { return int(atomic.LoadInt32(&s.reqs)) }

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// New starts a fixture server; it closes when the test ends.
func New(t testing.TB, o Options) *Server {
	t.Helper()
	s9, s8 := fixture(t, "season9_index.html"), fixture(t, "season8_index.html")
	div, detail := fixture(t, "divisions.json"), fixture(t, "detail.html")
	search := fixture(t, "list_search.html")
	if !o.Posted {
		search = fixture(t, "list_search_empty.html")
	}
	s := &Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&s.reqs, 1)
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/":
			_, _ = w.Write([]byte(`<a href="/season-9/">9</a><a href="/season-8/">8</a>`))
		case r.URL.Path == "/season-9/" || r.URL.Path == "/season-8/":
			switch {
			case q.Get("func") == "getSearchFields":
				_, _ = w.Write(div)
			case q.Get("content") == "detail":
				_, _ = w.Write(detail)
			case q.Get("pid") == "list":
				if o.SearchStatus != 0 {
					w.WriteHeader(o.SearchStatus)
					return
				}
				if q.Get("search[name]") != "King" || q.Get("search[firstname]") != "James" {
					t.Errorf("searched for %q %q", q.Get("search[firstname]"), q.Get("search[name]"))
				}
				_, _ = w.Write(search)
			case r.URL.Path == "/season-9/":
				_, _ = w.Write(s9)
			default:
				_, _ = w.Write(s8)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}
