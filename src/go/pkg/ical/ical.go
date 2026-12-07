// Package ical reads timed events from iCal (ICS) feeds: fetch with a short cache,
// singleflight and rate-limit handling, then expand recurrences and report the
// events that overlap a time window.
package ical

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	golangical "github.com/arran4/golang-ical"
	"github.com/teambition/rrule-go"
	"golang.org/x/sync/singleflight"
)

const (
	// rruleSearchBuffer is how far either side of the window we expand recurring events.
	// 24 h catches any event that started before or ends after the window on the same day.
	rruleSearchBuffer = 24 * time.Hour

	// calendarCacheTTL is how long a fetched feed body is reused before we re-fetch.
	// Calendars change slowly relative to how often we sync, so a few minutes collapses
	// the burst of identical requests a bulk/historical sync generates (one per activity,
	// all hitting the same feed) down to a single upstream fetch — the main driver of 429s.
	calendarCacheTTL = 5 * time.Minute

	// DefaultRateLimitBackoff is the suggested wait when a 429/503 response carries no
	// usable Retry-After (RateLimitError.RetryAfter is 0 then).
	DefaultRateLimitBackoff = 5 * time.Minute

	// UserAgent identifies FitGlue to calendar providers. Google's iCal endpoint rate-limits
	// (HTTP 429) unidentified clients — the Go default "Go-http-client/1.1" reads as a bot —
	// far more aggressively than a labelled client. This is why the same feed 429s the
	// enricher while a browser fetch of the URL succeeds.
	UserAgent = "FitGlue-Calendar-Enricher/1.0 (+https://fitglue.tech)"
)

// Event is a calendar event (or one expanded occurrence of a recurring one).
type Event struct {
	Summary    string
	Start, End time.Time
	// AllDay marks an event with no time of day (only AllDayOn returns these); Start
	// and End are then midnights in Europe/London, End exclusive.
	AllDay bool
}

// RateLimitError signals that a feed responded 429 (or 503). It carries the server's
// requested back-off (zero when none was usable).
type RateLimitError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("ical feed rate-limited: HTTP %d (retry after %v)", e.Status, e.RetryAfter)
}

// cachedCalendar is a fetched feed body plus the time it was retrieved.
// The raw body (not the parsed calendar) is cached so cache entries are immutable
// strings — safe to share across concurrent callers, with no risk of one goroutine
// mutating another's parsed calendar.
type cachedCalendar struct {
	body      string
	fetchedAt time.Time
}

// Reader fetches and queries iCal feeds. It is safe for concurrent use.
type Reader struct {
	client  *http.Client
	cacheMu sync.Mutex
	cache   map[string]cachedCalendar
	sf      singleflight.Group
}

// NewReader returns a Reader that fetches with client.
func NewReader(client *http.Client) *Reader {
	return &Reader{client: client, cache: make(map[string]cachedCalendar)}
}

// DefaultTimeout bounds a feed fetch by the Default reader.
const DefaultTimeout = 10 * time.Second

var (
	defaultOnce   sync.Once
	defaultReader *Reader
)

// Default is the process-wide reader (one feed cache for every enricher that reads a
// calendar: ical_title and the Hyrox tagger share it, so a feed is fetched once per cache
// window, not once per enricher). Tests inject their own NewReader instead.
func Default() *Reader {
	defaultOnce.Do(func() { defaultReader = NewReader(&http.Client{Timeout: DefaultTimeout}) })
	return defaultReader
}

// Overlapping returns the timed events on the feed at url whose range overlaps
// [start, end] by at least minOverlap, in feed order. All-day events are excluded;
// recurring events are expanded (EXDATE and RECURRENCE-ID overrides honoured), one
// Event per matching series (its first matching occurrence). A 429/503 is returned
// as *RateLimitError.
func (r *Reader) Overlapping(ctx context.Context, url string, start, end time.Time, minOverlap time.Duration) ([]Event, error) {
	cal, err := r.fetchCalendar(ctx, url)
	if err != nil {
		return nil, err
	}
	return overlappingEvents(cal, start, end, minOverlap), nil
}

// AllDayOn returns the feed's all-day events (DTSTART;VALUE=DATE) that cover at's date in
// Europe/London: start date <= that date < end date (DTEND is exclusive; no DTEND means
// one day). Overlapping never returns these, so a day-long entry cannot title every
// activity that day; this is for callers that know what they are looking for (a race on
// the race-day calendar). Recurring all-day events are not expanded. A 429/503 is
// returned as *RateLimitError.
func (r *Reader) AllDayOn(ctx context.Context, url string, at time.Time) ([]Event, error) {
	cal, err := r.fetchCalendar(ctx, url)
	if err != nil {
		return nil, err
	}
	return allDayEventsOn(cal, at), nil
}

func allDayEventsOn(cal *golangical.Calendar, at time.Time) []Event {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		loc = time.UTC
	}
	l := at.In(loc)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	var out []Event
	for _, component := range cal.Components {
		event, ok := component.(*golangical.VEvent)
		if !ok {
			continue
		}
		dtstart := event.GetProperty(golangical.ComponentPropertyDtStart)
		if dtstart == nil || !isDateOnly(dtstart) || event.GetProperty(golangical.ComponentPropertyRrule) != nil {
			continue
		}
		start, err := time.ParseInLocation("20060102", strings.TrimSpace(dtstart.Value), loc)
		if err != nil {
			continue
		}
		end := start.AddDate(0, 0, 1)
		if dtend := event.GetProperty(golangical.ComponentPropertyDtEnd); dtend != nil && isDateOnly(dtend) {
			if t, err := time.ParseInLocation("20060102", strings.TrimSpace(dtend.Value), loc); err == nil && t.After(start) {
				end = t
			}
		}
		if day.Before(start) || !day.Before(end) {
			continue
		}
		summary := event.GetProperty(golangical.ComponentPropertySummary)
		if summary == nil || strings.TrimSpace(summary.Value) == "" {
			continue
		}
		out = append(out, Event{Summary: strings.TrimSpace(summary.Value), Start: start, End: end, AllDay: true})
	}
	return out
}

// fetchCalendar returns the parsed feed for url, serving a recently-cached body when
// available. The parse happens per call (bodies, not parsed calendars, are cached) so
// callers never share a mutable *golangical.Calendar.
func (r *Reader) fetchCalendar(ctx context.Context, url string) (*golangical.Calendar, error) {
	body, err := r.fetchBody(ctx, url)
	if err != nil {
		return nil, err
	}
	cal, err := golangical.ParseCalendar(strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("parsing iCal: %w", err)
	}
	return cal, nil
}

// fetchBody returns the raw feed body for url, from cache when fresh, otherwise over the
// network. Concurrent misses for the same URL are collapsed by singleflight so a burst of
// activities sharing a feed produces a single upstream request. A 429/503 response is
// returned as *RateLimitError and is never cached.
func (r *Reader) fetchBody(ctx context.Context, url string) (string, error) {
	if body, ok := r.cachedBody(url); ok {
		return body, nil
	}

	v, err, _ := r.sf.Do(url, func() (interface{}, error) {
		// Re-check the cache inside the singleflight critical section: an earlier
		// concurrent caller may have populated it while we queued.
		if body, ok := r.cachedBody(url); ok {
			return body, nil
		}
		return r.doFetch(ctx, url)
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// cachedBody returns a cached feed body if one exists and is within the TTL.
func (r *Reader) cachedBody(url string) (string, bool) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if c, ok := r.cache[url]; ok && time.Since(c.fetchedAt) < calendarCacheTTL {
		return c.body, true
	}
	return "", false
}

// doFetch performs the actual HTTP GET, applies a descriptive User-Agent (Google
// rate-limits the Go default UA), stores successful bodies in the cache, and maps
// 429/503 to *RateLimitError.
func (r *Reader) doFetch(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "text/calendar, text/plain;q=0.9, */*;q=0.8")

	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return "", &RateLimitError{
			Status:     resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d fetching iCal", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading iCal body: %w", err)
	}

	r.cacheMu.Lock()
	r.cache[url] = cachedCalendar{body: string(body), fetchedAt: time.Now()}
	r.cacheMu.Unlock()

	return string(body), nil
}

// parseRetryAfter interprets a Retry-After header value, which per RFC 7231 is either a
// number of seconds or an HTTP date. Returns 0 when absent or unparseable so the caller
// can fall back to a default back-off.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// overlappingEvents returns the VEVENT entries whose time range
// overlaps [actStart, actEnd] by at least minOverlap.
// All-day events (DATE-only) are excluded.
// Recurring events (RRULE) are expanded; EXDATE-excluded occurrences are skipped.
func overlappingEvents(cal *golangical.Calendar, actStart, actEnd time.Time, minOverlap time.Duration) []Event {
	var matches []Event
	searchStart := actStart.Add(-rruleSearchBuffer)
	searchEnd := actEnd.Add(rruleSearchBuffer)

	// Index RECURRENCE-ID overrides by UID. When a single occurrence of a recurring
	// event is edited (moved or retitled), calendars emit a separate VEVENT carrying
	// the same UID plus a RECURRENCE-ID pointing at the original occurrence's time.
	// The recurring master is NOT given an EXDATE for that occurrence, so without
	// suppressing it here the master's phantom occurrence and the override event both
	// overlap the activity — producing a spurious "multiple events overlap" clash.
	overridden := recurrenceOverrides(cal)

	for _, component := range cal.Components {
		event, ok := component.(*golangical.VEvent)
		if !ok {
			continue
		}

		dtstart := event.GetProperty(golangical.ComponentPropertyDtStart)
		if dtstart == nil || isDateOnly(dtstart) {
			continue
		}

		evStart, err := parseEventTime(dtstart)
		if err != nil {
			continue
		}
		evEnd := evStart
		if dtend := event.GetProperty(golangical.ComponentPropertyDtEnd); dtend != nil && !isDateOnly(dtend) {
			if t, err := parseEventTime(dtend); err == nil {
				evEnd = t
			}
		}
		duration := evEnd.Sub(evStart)

		summary := event.GetProperty(golangical.ComponentPropertySummary)
		if summary == nil || strings.TrimSpace(summary.Value) == "" {
			continue
		}
		title := strings.TrimSpace(summary.Value)

		rruleProp := event.GetProperty(golangical.ComponentPropertyRrule)
		if rruleProp == nil {
			// Non-recurring: check overlap directly.
			if overlapDuration(actStart, actEnd, evStart, evEnd) >= minOverlap {
				matches = append(matches, Event{Summary: title, Start: evStart, End: evEnd})
			}
			continue
		}

		// Recurring event: collect EXDATE exclusions plus any occurrences that have been
		// replaced by an edited single instance (RECURRENCE-ID override), then expand and
		// check each remaining occurrence.
		exdates := parseExdates(event)
		if uid := eventUID(event); uid != "" {
			for t := range overridden[uid] {
				exdates[t] = struct{}{}
			}
		}

		option, err := rrule.StrToROption(rruleProp.Value)
		if err != nil {
			// Unparseable RRULE — fall back to checking the base occurrence.
			if overlapDuration(actStart, actEnd, evStart, evEnd) >= minOverlap {
				matches = append(matches, Event{Summary: title, Start: evStart, End: evEnd})
			}
			continue
		}
		option.Dtstart = evStart
		r, err := rrule.NewRRule(*option)
		if err != nil {
			continue
		}
		for _, occ := range r.Between(searchStart, searchEnd, true) {
			if isExdated(occ, exdates) {
				continue
			}
			occEnd := occ.Add(duration)
			if overlapDuration(actStart, actEnd, occ, occEnd) >= minOverlap {
				matches = append(matches, Event{Summary: title, Start: occ, End: occEnd})
				break
			}
		}
	}
	return matches
}

// recurrenceOverrides indexes, by UID, the set of occurrence times that have been
// replaced by an edited single instance — a VEVENT carrying a RECURRENCE-ID that
// points at the original occurrence in its recurring series. Times are normalised to
// UTC minute precision to match the EXDATE / occurrence comparison in isExdated.
func recurrenceOverrides(cal *golangical.Calendar) map[string]map[time.Time]struct{} {
	overrides := make(map[string]map[time.Time]struct{})
	for _, component := range cal.Components {
		event, ok := component.(*golangical.VEvent)
		if !ok {
			continue
		}
		ridProp := event.GetProperty(golangical.ComponentPropertyRecurrenceId)
		if ridProp == nil {
			continue
		}
		uid := eventUID(event)
		if uid == "" {
			continue
		}
		rid, err := parseEventTime(ridProp)
		if err != nil {
			continue
		}
		if overrides[uid] == nil {
			overrides[uid] = make(map[time.Time]struct{})
		}
		overrides[uid][rid.UTC().Truncate(time.Minute)] = struct{}{}
	}
	return overrides
}

// eventUID returns an event's UID, trimmed, or "" if absent.
func eventUID(event *golangical.VEvent) string {
	if p := event.GetProperty(golangical.ComponentPropertyUniqueId); p != nil {
		return strings.TrimSpace(p.Value)
	}
	return ""
}

// parseExdates collects all excluded datetime occurrences from an event's EXDATE properties.
// EXDATE values may be comma-separated within a single property, or spread across multiple
// EXDATE lines (both forms are valid per RFC 5545).
func parseExdates(event *golangical.VEvent) map[time.Time]struct{} {
	excluded := make(map[time.Time]struct{})
	for _, prop := range event.Properties {
		if !strings.EqualFold(prop.IANAToken, "EXDATE") {
			continue
		}
		// Value may be a comma-separated list of datetime strings sharing the same TZID.
		for _, dateStr := range strings.Split(prop.Value, ",") {
			dateStr = strings.TrimSpace(dateStr)
			if dateStr == "" {
				continue
			}
			// Reuse parseEventTime with a copy of the property set to this single date.
			tmp := prop
			tmp.Value = dateStr
			if t, err := parseEventTime(&tmp); err == nil {
				// Truncate to minute so EXDATE at e.g. T063000Z matches occurrence at T063000Z
				// even when there is sub-minute clock skew in the ICS feed.
				excluded[t.UTC().Truncate(time.Minute)] = struct{}{}
			}
		}
	}
	return excluded
}

// isExdated reports whether an occurrence is excluded by an EXDATE.
func isExdated(occ time.Time, exdates map[time.Time]struct{}) bool {
	_, excluded := exdates[occ.UTC().Truncate(time.Minute)]
	return excluded
}

func overlapDuration(aStart, aEnd, bStart, bEnd time.Time) time.Duration {
	start := aStart
	if bStart.After(start) {
		start = bStart
	}
	end := aEnd
	if bEnd.Before(end) {
		end = bEnd
	}
	if end.Before(start) {
		return 0
	}
	return end.Sub(start)
}

func isDateOnly(prop *golangical.IANAProperty) bool {
	if prop == nil {
		return false
	}
	for _, vals := range prop.ICalParameters {
		for _, v := range vals {
			if strings.EqualFold(v, "DATE") {
				return true
			}
		}
	}
	// Heuristic: date-only values are exactly 8 chars (YYYYMMDD)
	return len(strings.TrimSpace(prop.Value)) == 8
}

// parseEventTime parses a DTSTART/DTEND property, correctly applying the TZID
// parameter when present. The returned time preserves the original Location so
// that rrule-go can handle DST transitions correctly when expanding recurring
// events — without this, a weekly event at "6:30 AM London" would be generated
// at the wrong UTC offset once clocks change.
func parseEventTime(prop *golangical.IANAProperty) (time.Time, error) {
	value := strings.TrimSpace(prop.Value)

	for paramName, paramVals := range prop.ICalParameters {
		if strings.EqualFold(paramName, "TZID") && len(paramVals) > 0 {
			loc, err := time.LoadLocation(paramVals[0])
			if err != nil {
				return time.Time{}, fmt.Errorf("unknown timezone %q: %w", paramVals[0], err)
			}
			for _, layout := range []string{"20060102T150405", "20060102T150405Z"} {
				if t, err := time.ParseInLocation(layout, value, loc); err == nil {
					return t, nil // keep original Location; Go time comparisons are TZ-aware
				}
			}
			return time.Time{}, fmt.Errorf("cannot parse %q with TZID %q", value, paramVals[0])
		}
	}

	// UTC (trailing Z) or floating time
	for _, layout := range []string{"20060102T150405Z", "20060102T150405"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q", value)
}
