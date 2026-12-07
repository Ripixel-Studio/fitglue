package ical

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"
	"time"
)

func serve(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/calendar")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOverlappingReturnsTimes(t *testing.T) {
	evStart := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	evEnd := evStart.Add(95 * time.Minute)
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:a@x\r\nDTSTART:20261203T093000Z\r\nDTEND:20261203T110500Z\r\nSUMMARY:Hyrox London\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:b@x\r\nDTSTART:20261203T140000Z\r\nDTEND:20261203T150000Z\r\nSUMMARY:Later\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	srv := serve(t, body)

	r := NewReader(srv.Client())
	got, err := r.Overlapping(context.Background(), srv.URL, evStart.Add(2*time.Minute), evStart.Add(88*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 event, got %v", got)
	}
	if got[0].Summary != "Hyrox London" || !got[0].Start.Equal(evStart) || !got[0].End.Equal(evEnd) {
		t.Errorf("unexpected event %+v, want Hyrox London %v-%v", got[0], evStart, evEnd)
	}
}

func TestOverlappingRecurringReturnsOccurrenceTimes(t *testing.T) {
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:r@x\r\nDTSTART:20261101T180000Z\r\nDTEND:20261101T190000Z\r\nRRULE:FREQ=WEEKLY\r\nSUMMARY:Class\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	srv := serve(t, body)
	r := NewReader(srv.Client())
	// 1 Nov 2026 is a Sunday; 6 Dec is a Sunday too.
	got, err := r.Overlapping(context.Background(), srv.URL,
		time.Date(2026, 12, 6, 18, 5, 0, 0, time.UTC), time.Date(2026, 12, 6, 18, 50, 0, 0, time.UTC), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Start.Equal(time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)) || !got[0].End.Equal(time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)) {
		t.Errorf("unexpected occurrence %+v", got)
	}
}

func TestRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	_, err := NewReader(srv.Client()).Overlapping(context.Background(), srv.URL, time.Now(), time.Now().Add(time.Hour), time.Minute)
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
		t.Fatalf("want RateLimitError 2m, got %v", err)
	}
}

// Every enricher reading a feed shares Default's cache: ical_title and the Hyrox
// tagger once each fetched the Fitness Events feed per activity (more 429s).
func TestDefaultIsOneReader(t *testing.T) {
	if Default() == nil || Default() != Default() {
		t.Fatal("Default() is not one process-wide reader")
	}
}

func TestAllDayOn(t *testing.T) {
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:a@x\r\nDTSTART;VALUE=DATE:20270130\r\nDTEND;VALUE=DATE:20270131\r\nSUMMARY:Hyrox Manchester - Open Men's Singles\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:b@x\r\nDTSTART;VALUE=DATE:20270129\r\nDTEND;VALUE=DATE:20270201\r\nSUMMARY:Manchester weekend\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:c@x\r\nDTSTART;VALUE=DATE:20270130\r\nSUMMARY:No end date\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:d@x\r\nDTSTART:20270130T100000Z\r\nDTEND:20270130T113000Z\r\nSUMMARY:Timed\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	srv := serve(t, body)
	r := NewReader(srv.Client())
	london, _ := time.LoadLocation("Europe/London")
	names := func(evs []Event) []string {
		var out []string
		for _, e := range evs {
			out = append(out, e.Summary)
		}
		sort.Strings(out)
		return out
	}

	got, err := r.AllDayOn(context.Background(), srv.URL, time.Date(2027, 1, 30, 10, 15, 0, 0, london))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Hyrox Manchester - Open Men's Singles", "Manchester weekend", "No end date"}; !reflect.DeepEqual(names(got), want) {
		t.Errorf("30 Jan: %v, want %v", names(got), want)
	}
	// A late-evening UTC time that is already the next day in London is still matched by its London date.
	got, _ = r.AllDayOn(context.Background(), srv.URL, time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC))
	if want := []string{"Manchester weekend"}; !reflect.DeepEqual(names(got), want) {
		t.Errorf("31 Jan: %v, want %v", names(got), want)
	}
	got, _ = r.AllDayOn(context.Background(), srv.URL, time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC))
	if len(got) != 0 {
		t.Errorf("1 Feb (DTEND is exclusive): %v", names(got))
	}
	// Timed-overlap search still ignores all-day events (ical_title relies on that).
	ov, _ := r.Overlapping(context.Background(), srv.URL, time.Date(2027, 1, 30, 10, 0, 0, 0, time.UTC), time.Date(2027, 1, 30, 11, 30, 0, 0, time.UTC), 10*time.Minute)
	if want := []string{"Timed"}; !reflect.DeepEqual(names(ov), want) {
		t.Errorf("Overlapping: %v, want %v", names(ov), want)
	}
}
