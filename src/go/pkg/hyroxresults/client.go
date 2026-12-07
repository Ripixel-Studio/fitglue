package hyroxresults

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrNotPosted means the official result is not (yet) on the results site.
var ErrNotPosted = errors.New("hyroxresults: no result yet")

const (
	defaultBase = "https://results.hyrox.com"
	userAgent   = "FitGlue-Hyrox-Results/1.0 (+https://fitglue.tech)"
	startWindow = 15 * time.Minute
	maxDetails  = 3 // detail pages fetched per lookup
)

// Client looks results up on the official Hyrox results site.
type Client struct {
	HTTP    *http.Client
	BaseURL string // default https://results.hyrox.com
}

// Query identifies one athlete's race.
type Query struct {
	Date               time.Time // race day (calendar)
	Venue              string    // e.g. "London ExCEL"
	DivisionPrefix     string    // "H_", "HD_", "HPRO_", "HDP_", "HMR_"
	Surname, Firstname string
	ActivityStart      time.Time // when the recorded activity began
}

func (c *Client) base() string {
	if c.BaseURL == "" {
		return defaultBase
	}
	return strings.TrimRight(c.BaseURL, "/")
}

type statusError struct{ code int }

func (e statusError) Error() string { return fmt.Sprintf("hyroxresults: http %d", e.code) }

func (c *Client) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hyroxresults: fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError{resp.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("hyroxresults: read: %w", err)
	}
	return b, nil
}

func isNotFound(err error) bool {
	var se statusError
	return errors.As(err, &se) && se.code == http.StatusNotFound
}

var reSeasonLink = regexp.MustCompile(`season-(\d+)`)

// seasons returns the season numbers to look in: the highest linked from the
// base index, then the one before; 9 then 8 if discovery fails.
func (c *Client) seasons(ctx context.Context) []int {
	b, err := c.get(ctx, c.base()+"/")
	if err == nil {
		max := 0
		for _, m := range reSeasonLink.FindAllSubmatch(b, -1) {
			if n, _ := strconv.Atoi(string(m[1])); n > max {
				max = n
			}
		}
		if max > 1 {
			return []int{max, max - 1}
		}
	}
	return []int{9, 8}
}

// matchGroup picks the race group "<year> <venue>" whose venue words (letters only,
// case-insensitive) all appear among the calendar venue's words — "London ExCEL Arena"
// finds "2026 London Excel" — never a suffixed group ("2026 London Excel - Youngstars"),
// preferring the shortest name.
func matchGroup(groups []Group, year int, venue string) (Group, bool) {
	have := map[string]bool{}
	for _, w := range words(venue) {
		have[w] = true
	}
	var best Group
	found := false
	for _, g := range groups {
		rest, ok := strings.CutPrefix(g.Name, strconv.Itoa(year)+" ")
		if !ok || strings.Contains(rest, " - ") {
			continue
		}
		want := words(rest)
		if len(want) == 0 {
			continue
		}
		all := true
		for _, w := range want {
			all = all && have[w]
		}
		if !all {
			continue
		}
		if !found || len(g.Name) < len(best.Name) {
			best, found = g, true
		}
	}
	return best, found
}

// words are s's lower-case letter runs.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r < 'a' || r > 'z' })
}

// matchDivisions returns divisions whose code has exactly the prefix and whose
// label ends with the weekday.
func matchDivisions(divs []Division, prefix string, day time.Weekday) []Division {
	var out []Division
	for _, d := range divs {
		head, _, ok := strings.Cut(d.Code, "_")
		if !ok || head+"_" != prefix {
			continue
		}
		if strings.HasSuffix(strings.TrimSpace(d.Label), day.String()) {
			out = append(out, d)
		}
	}
	return out
}

// Find returns the athlete's official result for the race, or ErrNotPosted.
func (c *Client) Find(ctx context.Context, q Query) (*Result, error) {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return nil, err
	}
	d := q.Date
	year, weekday := d.Year(), d.Weekday()
	start := q.ActivityStart.In(loc)
	startClock := time.Duration(start.Hour())*time.Hour + time.Duration(start.Minute())*time.Minute + time.Duration(start.Second())*time.Second

	for _, n := range c.seasons(ctx) {
		season := "season-" + strconv.Itoa(n)
		idx, err := c.get(ctx, c.base()+"/"+season+"/")
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, err
		}
		g, ok := matchGroup(ParseGroups(idx, season), year, q.Venue)
		if !ok {
			continue
		}
		return c.findInGroup(ctx, season, g, q, weekday, startClock)
	}
	return nil, ErrNotPosted
}

func (c *Client) findInGroup(ctx context.Context, season string, g Group, q Query, day time.Weekday, startClock time.Duration) (*Result, error) {
	sbase := c.base() + "/" + season + "/"
	dv := url.Values{}
	dv.Set("content", "ajax2")
	dv.Set("func", "getSearchFields")
	dv.Set("options[b][lists][event_main_group]", g.Name)
	dv.Set("options[lang]", "EN_CAP")
	dv.Set("options[pid]", "start")
	b, err := c.get(ctx, sbase+"?"+dv.Encode())
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotPosted
		}
		return nil, err
	}
	divs, err := ParseDivisions(b)
	if err != nil {
		return nil, err
	}
	// Request budget: one division (the first match) and a few details.
	matched := matchDivisions(divs, q.DivisionPrefix, day)
	if len(matched) == 0 {
		return nil, ErrNotPosted
	}
	dvn := matched[0]
	sv := url.Values{}
	sv.Set("pid", "list")
	sv.Set("pidp", "start")
	sv.Set("event_main_group", g.Name)
	sv.Set("event", dvn.Code)
	sv.Set("search[name]", q.Surname)
	sv.Set("search[firstname]", q.Firstname)
	sv.Set("num_results", "50")
	lb, err := c.get(ctx, sbase+"?"+sv.Encode())
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotPosted
		}
		return nil, err
	}
	hits := ParseSearch(lb)
	if len(hits) > maxDetails {
		hits = hits[:maxDetails]
	}
	var best *Result
	var bestDiff time.Duration
	for _, h := range hits {
		ev := h.Event
		if ev == "" {
			ev = dvn.Code
		}
		u := sbase + "?content=detail&idp=" + url.QueryEscape(h.IDP) + "&event=" + url.QueryEscape(ev) + "&lang=EN_CAP"
		db, err := c.get(ctx, u)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, err
		}
		r, err := ParseDetail(db)
		if err != nil {
			if errors.Is(err, ErrUnparseable) {
				continue // DNF or not complete yet
			}
			return nil, err
		}
		diff := r.StartClock - startClock
		if diff < 0 {
			diff = -diff
		}
		if diff <= startWindow && (best == nil || diff < bestDiff) {
			r.URL = u
			best, bestDiff = r, diff
		}
	}
	if best == nil {
		return nil, ErrNotPosted
	}
	return best, nil
}
