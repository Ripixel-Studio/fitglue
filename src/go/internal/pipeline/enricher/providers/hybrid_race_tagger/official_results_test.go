package hybrid_race_tagger

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers"
	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers/user_input"
	"github.com/fitglue/server/src/go/pkg/bootstrap"
	"github.com/fitglue/server/src/go/pkg/hyrox"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	"github.com/fitglue/server/src/go/pkg/ical"
	pendinginput "github.com/fitglue/server/src/go/pkg/pending_input"
	"github.com/fitglue/server/src/go/pkg/testing/mocks"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The ExCeL race, 3 Dec 2026 (a Thursday). London is on UTC in December.
var (
	excelWatchStart = time.Date(2026, 12, 3, 9, 30, 24, 0, time.UTC) // Garmin
	excelGun        = time.Date(2026, 12, 3, 9, 30, 26, 0, time.UTC) // start mat
)

const excelTitle = "Hyrox Open Men's Solo - London Excel - 01:26:08"

// Official start offsets of the 16 segments, from the race replay (Rox Out / "<station> In").
var excelOffsets = []string{
	"0:00", "3:18", "9:43", "13:43", "19:19", "23:35", "30:16", "34:58",
	"42:17", "47:35", "53:15", "58:44", "1:00:40", "1:06:25", "1:11:18", "1:16:55",
}

var excelDurations = []string{
	"3:16", "4:48", "3:46", "3:39", "3:53", "4:31", "3:59", "5:54",
	"3:55", "5:06", "3:44", "1:40", "3:55", "4:30", "5:38", "9:14",
}

func resultsFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "pkg", "hyroxresults", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// resultsServer serves the results-site fixtures. posted=false answers the name search
// with no hits (the result is not up yet). reqs counts every request.
func resultsServer(t *testing.T, posted bool, reqs *int32) *httptest.Server {
	t.Helper()
	s9, s8 := resultsFixture(t, "season9_index.html"), resultsFixture(t, "season8_index.html")
	div, detail := resultsFixture(t, "divisions.json"), resultsFixture(t, "detail.html")
	search := resultsFixture(t, "list_search.html")
	if !posted {
		search = resultsFixture(t, "list_search_empty.html")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(reqs, 1)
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
	t.Cleanup(srv.Close)
	return srv
}

// calendarServer serves one iCal feed holding the given events.
func calendarServer(t *testing.T, events ...ical.Event) *httptest.Server {
	t.Helper()
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n")
	for i, e := range events {
		b.WriteString("BEGIN:VEVENT\r\nUID:ev" + string(rune('a'+i)) + "@x\r\n")
		if allDay(e) {
			b.WriteString("DTSTART;VALUE=DATE:" + e.Start.Format("20060102") + "\r\n")
			b.WriteString("DTEND;VALUE=DATE:" + e.End.Format("20060102") + "\r\n")
		} else {
			b.WriteString("DTSTART:" + e.Start.UTC().Format("20060102T150405Z") + "\r\n")
			b.WriteString("DTEND:" + e.End.UTC().Format("20060102T150405Z") + "\r\n")
		}
		b.WriteString("SUMMARY:" + e.Summary + "\r\nEND:VEVENT\r\n")
	}
	b.WriteString("END:VCALENDAR\r\n")
	body := b.String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/calendar")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func excelEvent(summary string) ical.Event {
	return ical.Event{Summary: summary, Start: time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC), End: time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)}
}

// garminRace is the Garmin recording of the ExCeL race: one lap, 86m17s.
func garminRace(start time.Time, secs float64) *pbactivity.StandardizedActivity {
	lap := &pbactivity.Lap{StartTime: timestamppb.New(start), TotalElapsedTime: secs, TotalDistance: 8100}
	return &pbactivity.StandardizedActivity{
		Source:     pbactivity.ActivitySource_SOURCE_STRAVA,
		ExternalId: "17000000001",
		Name:       "London Workout",
		Type:       pbactivity.ActivityType_ACTIVITY_TYPE_WORKOUT,
		StartTime:  timestamppb.New(start),
		Sessions: []*pbactivity.Session{{
			StartTime:        timestamppb.New(start),
			TotalElapsedTime: secs,
			TotalDistance:    8100,
			Laps:             []*pbactivity.Lap{lap},
		}},
	}
}

type officialFixture struct {
	p       *HybridRaceTaggerProvider
	db      *mocks.MockDatabase
	created []*pbpipeline.PendingInput
	reqs    int32
	inputs  map[string]string
}

func newOfficialFixture(t *testing.T, posted bool, events ...ical.Event) *officialFixture {
	t.Helper()
	f := &officialFixture{db: &mocks.MockDatabase{}}
	f.db.CreatePendingInputFunc = func(ctx context.Context, userID string, in *pbpipeline.PendingInput) error {
		f.created = append(f.created, in)
		return nil
	}
	results := resultsServer(t, posted, &f.reqs)
	cal := calendarServer(t, events...)
	f.p = &HybridRaceTaggerProvider{
		service: &bootstrap.Service{DB: f.db},
		ical:    ical.NewReader(cal.Client()),
		results: &hyroxresults.Client{HTTP: results.Client(), BaseURL: results.URL},
	}
	f.inputs = map[string]string{
		"race_calendar_url": cal.URL,
		"results_name":      "King|James",
		"results_gender":    "men",
		"activity_id":       "act-uuid-1",
		"pipeline_id":       "pipe-1",
	}
	return f
}

func clockSecs(t *testing.T, s string) time.Duration {
	t.Helper()
	v, ok := hyrox.ParseClock(s)
	if !ok {
		t.Fatalf("bad clock %q", s)
	}
	return time.Duration(v) * time.Second
}

// assertOfficialResult checks the output of a calendar race whose official result is in.
func assertOfficialResult(t *testing.T, a *pbactivity.StandardizedActivity, got *providers.EnrichmentResult) {
	t.Helper()
	if !strings.Contains(got.Description, "🏆 Division: Open Men\n⏱️ Split Times:\nRun 1: 3:16 (at 0:00)\nSki Erg: 4:48 (at 3:18)\n") {
		t.Errorf("description lacks the official block:\n%s", got.Description)
	}
	if !strings.Contains(got.Description, "🏅 Overall Rank: 765\n🏅 Age Group Rank: 184") {
		t.Errorf("description lacks the ranks:\n%s", got.Description)
	}
	if !strings.Contains(got.Description, "Roxzone: 14:48") {
		t.Errorf("description lacks the Roxzone:\n%s", got.Description)
	}
	if got.SectionHeader != officialSectionHeader || !strings.HasPrefix(got.Description, officialSectionHeader+"\n") {
		t.Errorf("section header %q, description must start with it:\n%s", got.SectionHeader, got.Description)
	}
	// The written block reads back as official splits with exact offsets.
	sp, ok := hyrox.ParseOfficialSplits(got.Description)
	if !ok || len(sp.Segments) != 16 || !sp.ExactStarts() {
		t.Errorf("block does not read back as 16 exact segments: %+v", sp)
	}
	if got.Name != excelTitle {
		t.Errorf("name %q, want %q", got.Name, excelTitle)
	}
	if got.ActivityType != pbactivity.ActivityType_ACTIVITY_TYPE_WORKOUT {
		t.Errorf("type %v", got.ActivityType)
	}
	if len(got.Tags) != 1 || got.Tags[0] != "HYROX" {
		t.Errorf("tags %v", got.Tags)
	}
	if got.HybridRaceSummary == nil || len(got.HybridRaceSummary.Segments) != 16 {
		t.Fatalf("summary %+v", got.HybridRaceSummary)
	}
	for i, seg := range got.HybridRaceSummary.Segments {
		want := excelGun.Add(clockSecs(t, excelOffsets[i]))
		if !seg.StartTime.AsTime().Equal(want) {
			t.Errorf("segment %d (%s) starts %v, want %v", i, seg.Label, seg.StartTime.AsTime(), want)
		}
		if d := time.Duration(seg.DurationSeconds) * time.Second; d != clockSecs(t, excelDurations[i]) {
			t.Errorf("segment %d (%s) lasts %v, want %s", i, seg.Label, d, excelDurations[i])
		}
	}
	// The Garmin lap is not remapped onto stations.
	if n := len(a.Sessions[0].Laps); n != 1 {
		t.Errorf("laps = %d, want the one Garmin lap", n)
	}
}

func TestOfficialFromResult_ExcelOffsets(t *testing.T) {
	r, err := hyroxresults.ParseDetail(resultsFixture(t, "detail.html"))
	if err != nil {
		t.Fatal(err)
	}
	sp, ranks := officialFromResult(r)
	if len(sp.Segments) != 16 || !sp.ExactStarts() {
		t.Fatalf("splits %+v", sp)
	}
	for i, seg := range sp.Segments {
		if got := time.Duration(seg.StartOffsetSeconds) * time.Second; got != clockSecs(t, excelOffsets[i]) {
			t.Errorf("segment %d (%s) at %v, want %s", i, seg.Label, got, excelOffsets[i])
		}
		if got := time.Duration(seg.Seconds) * time.Second; got != clockSecs(t, excelDurations[i]) {
			t.Errorf("segment %d (%s) lasts %v, want %s", i, seg.Label, got, excelDurations[i])
		}
		if seg.IsRun != (i%2 == 0) {
			t.Errorf("segment %d IsRun %v", i, seg.IsRun)
		}
	}
	if sp.Segments[1].Key != "skierg" || sp.Segments[15].Key != "wall_balls" || sp.Segments[14].Key != "run_8" {
		t.Errorf("keys %+v", sp.Segments)
	}
	if sp.RoxzoneSeconds != 14*60+48 {
		t.Errorf("roxzone %v", sp.RoxzoneSeconds)
	}
	if ranks.Overall != 765 || ranks.AgeGroup != 184 {
		t.Errorf("ranks %+v", ranks)
	}
}

func TestOfficialInputData_Excel(t *testing.T) {
	r, err := hyroxresults.ParseDetail(resultsFixture(t, "detail.html"))
	if err != nil {
		t.Fatal(err)
	}
	div, _ := hyrox.DivisionByKey("men_open")
	data := OfficialInputData(r, div)
	if data["title"] != excelTitle {
		t.Errorf("title %q", data["title"])
	}
	if data["start_clock"] != "09:30:26" {
		t.Errorf("start_clock %q", data["start_clock"])
	}
	if !strings.HasPrefix(data["official_block"], "🏆 Division: Open Men\n") {
		t.Errorf("block %q", data["official_block"])
	}
}

func TestCalendarRaceResultReady(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	a := garminRace(excelWatchStart, 86*60+17)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		var wait *user_input.WaitForInputError
		if errors.As(err, &wait) {
			t.Fatalf("raised a pending input: %+v", wait)
		}
		t.Fatal(err)
	}
	assertOfficialResult(t, a, res)
	if len(f.created) != 0 {
		t.Errorf("created %d pending inputs, want none", len(f.created))
	}
}

func TestCalendarRaceNotPosted(t *testing.T) {
	f := newOfficialFixture(t, false, excelEvent("Hyrox London ExCEL - Singles"))
	a := garminRace(excelWatchStart, 86*60+17)
	before := time.Now()
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.Description != "⏱️ Official results: waiting for HYROX to publish…" {
		t.Errorf("description %q", res.Description)
	}
	if res.SectionHeader != "⏱️ Official results:" {
		t.Errorf("section header %q", res.SectionHeader)
	}
	if len(res.Tags) != 1 || res.Tags[0] != "HYROX" {
		t.Errorf("tags %v", res.Tags)
	}
	if res.ActivityType != pbactivity.ActivityType_ACTIVITY_TYPE_WORKOUT {
		t.Errorf("type %v", res.ActivityType)
	}
	if res.HybridRaceSummary != nil {
		t.Errorf("one lap was mapped into a summary: %+v", res.HybridRaceSummary)
	}
	if res.Name != "" {
		t.Errorf("name %q set before the result is in", res.Name)
	}
	if len(f.created) != 1 {
		t.Fatalf("created %d pending inputs, want 1", len(f.created))
	}
	in := f.created[0]
	wantID := pendinginput.GenerateID(a.Source.String(), a.ExternalId, "hybrid_race_tagger:official")
	if in.ActivityId != wantID {
		t.Errorf("id %q, want %q", in.ActivityId, wantID)
	}
	if in.ActivityId == pendinginput.GenerateID(a.Source.String(), a.ExternalId, "hybrid_race_tagger") {
		t.Error("official input collides with race_selection")
	}
	if in.EnricherProviderId != "hybrid_race_tagger" || !in.AutoPopulated || !in.ContinuedWithoutResolution {
		t.Errorf("input flags %+v", in)
	}
	if in.Status != pbpipeline.PendingInput_STATUS_WAITING || in.UserId != "u1" {
		t.Errorf("status %v user %q", in.Status, in.UserId)
	}
	if in.LinkedActivityId != "act-uuid-1" || in.PipelineId != "pipe-1" {
		t.Errorf("linked %q pipeline %q", in.LinkedActivityId, in.PipelineId)
	}
	dl := in.AutoDeadline.AsTime()
	if dl.Before(before.Add(48*time.Hour-time.Minute)) || dl.After(time.Now().Add(48*time.Hour+time.Minute)) {
		t.Errorf("deadline %v, want now+48h", dl)
	}
	m := in.ProviderMetadata
	want := map[string]string{
		"kind":            "official_results",
		"calendar_title":  "Hyrox London ExCEL - Singles",
		"calendar_start":  "2026-12-03T09:30:00Z",
		"venue":           "London ExCEL",
		"division_prefix": "H_",
		"division_key":    "men_open",
		"activity_start":  "2026-12-03T09:30:24Z",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("metadata %s = %q, want %q", k, m[k], v)
		}
	}
	if len(in.RequiredFields) == 0 {
		t.Error("no required fields")
	}
}

// A lookup error that is not "not posted" (site down) waits the same way.
func TestCalendarRaceLookupErrorWaits(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	f.p.results = &hyroxresults.Client{BaseURL: "http://127.0.0.1:1"}
	a := garminRace(excelWatchStart, 86*60+17)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.SectionHeader != officialSectionHeader || len(f.created) != 1 {
		t.Errorf("header %q, %d pending inputs", res.SectionHeader, len(f.created))
	}
}

func TestEnrichResumeOfficial(t *testing.T) {
	r, err := hyroxresults.ParseDetail(resultsFixture(t, "detail.html"))
	if err != nil {
		t.Fatal(err)
	}
	r.URL = "https://results.hyrox.com/season-9/?content=detail&idp=LR3MS4JI5E0B8D"
	div, _ := hyrox.DivisionByKey("men_open")
	pi := &pbpipeline.PendingInput{
		Status:             pbpipeline.PendingInput_STATUS_COMPLETED,
		EnricherProviderId: "hybrid_race_tagger",
		InputData:          OfficialInputData(r, div),
		ProviderMetadata:   map[string]string{"kind": "official_results", "division_key": "men_open"},
	}
	a := garminRace(excelWatchStart, 86*60+17)
	p := &HybridRaceTaggerProvider{}
	res, err := p.EnrichResume(context.Background(), a, hrtUser(), pi)
	if err != nil {
		t.Fatal(err)
	}
	assertOfficialResult(t, a, res)
	if !strings.Contains(res.Description, "🔗 Official result: https://results.hyrox.com/") {
		t.Errorf("no link:\n%s", res.Description)
	}
}

// A re-run after the official input completed re-applies it, without a new lookup.
func TestCalendarRaceReappliesCompletedOfficialInput(t *testing.T) {
	f := newOfficialFixture(t, false, excelEvent("Hyrox London ExCEL - Singles"))
	r, err := hyroxresults.ParseDetail(resultsFixture(t, "detail.html"))
	if err != nil {
		t.Fatal(err)
	}
	div, _ := hyrox.DivisionByKey("men_open")
	a := garminRace(excelWatchStart, 86*60+17)
	officialID := pendinginput.GenerateID(a.Source.String(), a.ExternalId, "hybrid_race_tagger:official")
	f.db.GetPendingInputFunc = func(ctx context.Context, userID, id string) (*pbpipeline.PendingInput, error) {
		if id != officialID {
			return nil, nil
		}
		return &pbpipeline.PendingInput{
			Status: pbpipeline.PendingInput_STATUS_COMPLETED, EnricherProviderId: "hybrid_race_tagger",
			InputData:        OfficialInputData(r, div),
			ProviderMetadata: map[string]string{"kind": "official_results", "division_key": "men_open"},
		}, nil
	}
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	assertOfficialResult(t, a, res)
	if len(f.created) != 0 {
		t.Errorf("created %d pending inputs", len(f.created))
	}
}

// Review Focus 1: a Hyrox class, sim or spectating is not a race.
func TestHyroxClassIsNotARace(t *testing.T) {
	for _, summary := range []string{"Hyrox Class", "Hyrox Sim", "HYROX Simulation", "Hyrox training", "Spectating Hyrox London"} {
		t.Run(summary, func(t *testing.T) {
			f := newOfficialFixture(t, true, excelEvent(summary))
			a := garminRace(excelWatchStart, 86*60+17)
			a.Name = "Hyrox"
			a.Sessions[0] = hyroxLikeSession()
			a.Sessions[0].StartTime = timestamppb.New(excelWatchStart)
			a.Sessions[0].TotalElapsedTime = 86*60 + 17
			_, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
			var wait *user_input.WaitForInputError
			if !errors.As(err, &wait) || wait.RequiredFields[0] != "race_selection" {
				t.Errorf("want today's race_selection path, got %v", err)
			}
			if n := atomic.LoadInt32(&f.reqs); n != 0 {
				t.Errorf("%d results-site requests, want none", n)
			}
			if len(f.created) != 0 {
				t.Errorf("created %d pending inputs", len(f.created))
			}
		})
	}
	// With auto_preset configured the class takes the preset, still with no lookup.
	f := newOfficialFixture(t, true, excelEvent("Hyrox Class"))
	f.inputs["auto_preset"] = "hyrox_men_open"
	a := garminRace(excelWatchStart, 86*60+17)
	a.Name = "Hyrox"
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil || res.Metadata["preset"] != "Hyrox - Men's Open" {
		t.Errorf("auto preset path: %v %+v", err, res)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 {
		t.Errorf("%d results-site requests, want none", n)
	}
}

// Review Focus 2: a warm-up recorded before the gun is not the race.
func TestWarmupBeforeGunIgnored(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	a := garminRace(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), 20*60)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.Metadata["reason"] != "not_hybrid_race_candidate" {
		t.Errorf("want today's skip, got %+v", res.Metadata)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 || len(f.created) != 0 {
		t.Errorf("%d results requests, %d pending inputs", n, len(f.created))
	}
}

func TestNoCalendarConfigured(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	delete(f.inputs, "race_calendar_url")
	a := garminRace(excelWatchStart, 86*60+17)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.Metadata["reason"] != "not_hybrid_race_candidate" {
		t.Errorf("want today's skip, got %+v", res.Metadata)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 || len(f.created) != 0 {
		t.Errorf("%d results requests, %d pending inputs", n, len(f.created))
	}
}

// An old race whose description already carries ROXFIT's official splits keeps today's path.
func TestCalendarRaceWithRoxfitSplitsKeepsTodaysPath(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	f.inputs["auto_preset"] = "hyrox_men_open"
	a := garminRace(excelWatchStart, 86*60+17)
	a.Name = "HYROX - Birmingham - 01:15:29"
	a.Description = roxfitBirmingham
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Metadata["split_source"] != "official_description" {
		t.Errorf("metadata %+v", res.Metadata)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 {
		t.Errorf("%d results requests", n)
	}
}

func TestCalendarRaceDivision(t *testing.T) {
	cases := []struct {
		title, gender, key, prefix string
	}{
		{"Hyrox London ExCEL - Singles", "men", "men_open", "H_"},
		{"Hyrox London ExCEL - Open", "women", "women_open", "H_"},
		{"Hyrox London ExCEL", "", "men_open", "H_"},
		{"Hyrox Birmingham - Pro", "men", "men_pro", "HPRO_"},
		{"Hyrox Birmingham - Doubles", "men", "men_doubles", "HD_"},
		{"Hyrox Birmingham - Pro Doubles", "women", "women_pro_doubles", "HDP_"},
		{"Hyrox Birmingham - Mixed Doubles", "men", "mixed_doubles", "HD_"},
	}
	for _, c := range cases {
		cal := calendarServer(t, excelEvent(c.title))
		ev, div, ok, err := calendarRace(context.Background(), ical.NewReader(cal.Client()), cal.URL, garminRace(excelWatchStart, 86*60+17), c.gender)
		if err != nil || !ok || ev == nil {
			t.Errorf("%q: not a race", c.title)
			continue
		}
		if div.Key != c.key || divisionPrefix(div) != c.prefix {
			t.Errorf("%q/%s: %s %s, want %s %s", c.title, c.gender, div.Key, divisionPrefix(div), c.key, c.prefix)
		}
	}
	// A relay leg is not a whole race: not taken.
	cal := calendarServer(t, excelEvent("Hyrox London ExCEL - Relay"))
	if _, _, ok, _ := calendarRace(context.Background(), ical.NewReader(cal.Client()), cal.URL, garminRace(excelWatchStart, 86*60+17), "men"); ok {
		t.Error("relay taken as a race")
	}
}

func TestVenueFromTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Hyrox London ExCEL - Singles":        "London ExCEL",
		"HYROX Birmingham - Pro Doubles":      "Birmingham",
		"Hyrox - London Olympia - Open Men's": "London Olympia",
	} {
		if got := venueFromTitle(in); got != want {
			t.Errorf("venueFromTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRaceStartUsesGunOnlyNearWatchStart(t *testing.T) {
	watch := timestamppb.New(excelWatchStart)
	if got := raceStart(watch, "09:30:26").AsTime(); !got.Equal(excelGun) {
		t.Errorf("near gun: %v, want %v", got, excelGun)
	}
	if got := raceStart(watch, "10:00:00").AsTime(); !got.Equal(excelWatchStart) {
		t.Errorf("gun 30 min off: %v, want the watch start", got)
	}
	if got := raceStart(watch, "").AsTime(); !got.Equal(excelWatchStart) {
		t.Errorf("no gun: %v", got)
	}
	// British Summer Time: the gun is London local time.
	summer := timestamppb.New(time.Date(2026, 6, 6, 8, 0, 10, 0, time.UTC)) // 09:00:10 BST
	if got := raceStart(summer, "09:00:15").AsTime(); !got.Equal(time.Date(2026, 6, 6, 8, 0, 15, 0, time.UTC)) {
		t.Errorf("BST: %v", got)
	}
}

// James's real Garmin Hyrox recording is sport=running/indoor_running ("Indoor Track") and
// reaches FitGlue as a Strava Run: the calendar decides, not the type.
func TestCalendarRaceRunTypeResultReady(t *testing.T) {
	for _, typ := range []pbactivity.ActivityType{
		pbactivity.ActivityType_ACTIVITY_TYPE_RUN,
		pbactivity.ActivityType_ACTIVITY_TYPE_VIRTUAL_RUN,
		pbactivity.ActivityType_ACTIVITY_TYPE_TRAIL_RUN,
	} {
		t.Run(typ.String(), func(t *testing.T) {
			f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
			a := garminRace(excelWatchStart, 86*60+17)
			a.Type = typ
			a.Name = "Indoor Track"
			res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
			if err != nil {
				t.Fatal(err)
			}
			assertOfficialResult(t, a, res)
		})
	}
}

// A run that is no Hyrox race stays untouched, even with the calendar configured.
func TestOrdinaryRunUntouched(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Dentist"))
	a := garminRace(excelWatchStart, 40*60)
	a.Type = pbactivity.ActivityType_ACTIVITY_TYPE_RUN
	a.Name = "Morning Run"
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Metadata["reason"] != "not_hybrid_race_candidate" || res.Description != "" || res.Name != "" {
		t.Errorf("ordinary run changed: %+v", res)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 || len(f.created) != 0 {
		t.Errorf("%d results requests, %d pending inputs", n, len(f.created))
	}
}

// A calendar race recorded with no laps at all still goes on the official path.
func TestCalendarRaceNoLaps(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	a := garminRace(excelWatchStart, 86*60+17)
	a.Type = pbactivity.ActivityType_ACTIVITY_TYPE_RUN
	a.Sessions[0].Laps = nil
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != excelTitle {
		t.Errorf("name %q, metadata %+v", res.Name, res.Metadata)
	}
}

func rateLimitedCalendar(t *testing.T, retryAfter string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A rate-limited (or failing) race calendar retries the activity later, never prompts.
func TestCalendarFeedErrorRetries(t *testing.T) {
	for _, c := range []struct {
		name, retryAfter string
		want             time.Duration
	}{
		{"retry-after", "120", 120 * time.Second},
		{"no retry-after", "", ical.DefaultRateLimitBackoff},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOfficialFixture(t, true)
			cal := rateLimitedCalendar(t, c.retryAfter)
			f.p.ical = ical.NewReader(cal.Client())
			f.inputs["race_calendar_url"] = cal.URL
			a := garminRace(excelWatchStart, 86*60+17)
			a.Type = pbactivity.ActivityType_ACTIVITY_TYPE_RUN
			_, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
			var re *providers.RetryableError
			if !errors.As(err, &re) {
				t.Fatalf("want RetryableError, got %v", err)
			}
			if re.RetryAfter != c.want {
				t.Errorf("retry after %v, want %v", re.RetryAfter, c.want)
			}
			if n := atomic.LoadInt32(&f.reqs); n != 0 || len(f.created) != 0 {
				t.Errorf("%d results requests, %d pending inputs", n, len(f.created))
			}
		})
	}
	// A plain fetch error (unreachable feed) retries too, with the default backoff.
	f := newOfficialFixture(t, true)
	f.inputs["race_calendar_url"] = "http://127.0.0.1:1/feed.ics"
	a := garminRace(excelWatchStart, 86*60+17)
	_, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	var re *providers.RetryableError
	if !errors.As(err, &re) || re.RetryAfter != ical.DefaultRateLimitBackoff {
		t.Errorf("unreachable feed: %v", err)
	}
}

// On the last attempt (doNotRetry) a feed error falls back to today's path.
func TestCalendarFeedErrorDoNotRetryFallsBack(t *testing.T) {
	f := newOfficialFixture(t, true)
	cal := rateLimitedCalendar(t, "")
	f.p.ical = ical.NewReader(cal.Client())
	f.inputs["race_calendar_url"] = cal.URL
	a := garminRace(excelWatchStart, 86*60+17)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, true)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.Metadata["reason"] != "not_hybrid_race_candidate" {
		t.Errorf("want today's skip, got %+v", res.Metadata)
	}
}

// excelWithMats is the Excel result with its replay mats rewritten by edit.
func excelWithMats(t *testing.T, edit func([]hyroxresults.Mat) []hyroxresults.Mat) *hyroxresults.Result {
	t.Helper()
	r, err := hyroxresults.ParseDetail(resultsFixture(t, "detail.html"))
	if err != nil {
		t.Fatal(err)
	}
	r.Mats = edit(append([]hyroxresults.Mat(nil), r.Mats...))
	return r
}

func assertExcelDurations(t *testing.T, sp hyrox.Splits) {
	t.Helper()
	if len(sp.Segments) != 16 {
		t.Fatalf("segments %d", len(sp.Segments))
	}
	for i, seg := range sp.Segments {
		if got := time.Duration(seg.Seconds) * time.Second; got != clockSecs(t, excelDurations[i]) {
			t.Errorf("segment %d (%s) lasts %v, want %s", i, seg.Label, got, excelDurations[i])
		}
	}
}

// A missed "Rox Out" read once shifted every later run onto the next station's mat;
// now any gap means no offsets at all, never wrong ones.
func TestOfficialFromResult_MissingRoxOutDropsAllOffsets(t *testing.T) {
	r := excelWithMats(t, func(ms []hyroxresults.Mat) []hyroxresults.Mat {
		n := 0
		for i, m := range ms {
			if m.Label == "Rox Out" {
				if n++; n == 3 { // the one after the sled pull: Run 4's start
					return append(ms[:i], ms[i+1:]...)
				}
			}
		}
		t.Fatal("fixture has no third Rox Out")
		return nil
	})
	sp, _ := officialFromResult(r)
	assertExcelDurations(t, sp)
	if sp.ExactStarts() {
		t.Fatal("ExactStarts with a missing mat")
	}
	for i, seg := range sp.Segments {
		if seg.HasOffset {
			t.Errorf("segment %d (%s) has an offset %v", i, seg.Label, seg.StartOffsetSeconds)
		}
	}
	if block := hyrox.FormatOfficialBlock("Open Men", sp, hyrox.Ranks{}, ""); strings.Contains(block, "(at ") {
		t.Errorf("block carries offsets:\n%s", block)
	}
}

// A duplicate "Rox Out" read (a second crossing a few seconds later) must not shift
// later runs: the offsets stay the Excel ones.
func TestOfficialFromResult_DuplicateRoxOutKeepsOffsets(t *testing.T) {
	r := excelWithMats(t, func(ms []hyroxresults.Mat) []hyroxresults.Mat {
		for i, m := range ms {
			if m.Label == "Rox Out" {
				dup := hyroxresults.Mat{Label: "Rox Out", At: m.At + 4*time.Second}
				return append(ms[:i+1], append([]hyroxresults.Mat{dup}, ms[i+1:]...)...)
			}
		}
		t.Fatal("fixture has no Rox Out")
		return nil
	})
	sp, _ := officialFromResult(r)
	assertExcelDurations(t, sp)
	if !sp.ExactStarts() {
		t.Fatal("a duplicate mat lost the offsets")
	}
	for i, seg := range sp.Segments {
		if got := time.Duration(seg.StartOffsetSeconds) * time.Second; got != clockSecs(t, excelOffsets[i]) {
			t.Errorf("segment %d (%s) at %v, want %s", i, seg.Label, got, excelOffsets[i])
		}
	}
}

// A station mat missing (its "In" never read) also drops every offset.
func TestOfficialFromResult_MissingStationInDropsAllOffsets(t *testing.T) {
	r := excelWithMats(t, func(ms []hyroxresults.Mat) []hyroxresults.Mat {
		for i, m := range ms {
			if strings.HasSuffix(m.Label, "Row In") {
				return append(ms[:i], ms[i+1:]...)
			}
		}
		t.Fatal("fixture has no Row In")
		return nil
	})
	sp, _ := officialFromResult(r)
	assertExcelDurations(t, sp)
	for i, seg := range sp.Segments {
		if seg.HasOffset {
			t.Errorf("segment %d (%s) has an offset", i, seg.Label)
		}
	}
}

// A missed chip read on the results page ("–" in the replay) parses, and the result
// carries its durations without any offsets.
func TestOfficialFromResult_MissedReplayReadOnThePage(t *testing.T) {
	src := string(resultsFixture(t, "detail.html"))
	missed := strings.Replace(src, `<td class="time_day">09:49:44</td>
<td class="time">00:19:19</td>`, `<td class="time_day">–</td>
<td class="time">–</td>`, 1)
	r, err := hyroxresults.ParseDetail([]byte(missed))
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := officialFromResult(r)
	assertExcelDurations(t, sp)
	if sp.ExactStarts() || sp.Segments[1].HasOffset {
		t.Errorf("offsets kept after a missed read: %+v", sp.Segments[:3])
	}
}

// The tagger's default calendar reader is the process-wide one ical_title uses.
func TestDefaultIcalReaderIsShared(t *testing.T) {
	p := &HybridRaceTaggerProvider{}
	if p.icalReader() != ical.Default() {
		t.Fatal("tagger builds its own calendar reader")
	}
}

// F6: the calendar title's venue with the year and a division word in it still yields
// the venue words the results-site group is matched on.
func TestVenueFromTitleExtraWords(t *testing.T) {
	for in, want := range map[string]string{
		"HYROX London ExCEL Singles 2026": "London ExCEL",
		"Hyrox London ExCEL - Singles":    "London ExCEL",
	} {
		if got := venueFromTitle(in); got != want {
			t.Errorf("venueFromTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

// allDay: a test event at midnight-to-midnight is written to the feed as an all-day event.
func allDay(e ical.Event) bool {
	return e.Start.Hour() == 0 && e.Start.Minute() == 0 && e.End.Sub(e.Start)%(24*time.Hour) == 0 && e.End.After(e.Start)
}

// allDayEvent is a calendar entry with no time, the way James adds most races (Manchester,
// Glasgow).
func allDayEvent(summary string, y int, m time.Month, d int) ical.Event {
	return ical.Event{Summary: summary, Start: time.Date(y, m, d, 0, 0, 0, 0, time.UTC), End: time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)}
}

func TestAllDayCalendarRaceResultReady(t *testing.T) {
	f := newOfficialFixture(t, true, allDayEvent("Hyrox London ExCEL - Singles", 2026, 12, 3))
	a := garminRace(excelWatchStart, 86*60+17)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	assertOfficialResult(t, a, res)
}

func TestAllDayCalendarRaceNotPostedWaits(t *testing.T) {
	f := newOfficialFixture(t, false, allDayEvent("Hyrox London ExCEL - Singles", 2026, 12, 3))
	a := garminRace(excelWatchStart, 86*60+17)
	if _, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false); err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if len(f.created) != 1 {
		t.Errorf("created %d pending inputs, want the one official_results input", len(f.created))
	}
}

func TestAllDayWarmupIsNotTheRace(t *testing.T) {
	f := newOfficialFixture(t, true, allDayEvent("Hyrox London ExCEL - Singles", 2026, 12, 3))
	a := garminRace(time.Date(2026, 12, 3, 8, 30, 0, 0, time.UTC), 30*60)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.Metadata["reason"] != "not_hybrid_race_candidate" {
		t.Errorf("a 30-min warm-up on race day was taken as the race: %+v", res.Metadata)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 || len(f.created) != 0 {
		t.Errorf("%d results requests, %d pending inputs", n, len(f.created))
	}
}

func TestShortSessionInsideTimedRaceIsNotTheRace(t *testing.T) {
	f := newOfficialFixture(t, true, excelEvent("Hyrox London ExCEL - Singles"))
	a := garminRace(time.Date(2026, 12, 3, 9, 35, 0, 0, time.UTC), 40*60)
	res, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false)
	if err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if res.Metadata["reason"] != "not_hybrid_race_candidate" {
		t.Errorf("a 40-min session was taken as the race: %+v", res.Metadata)
	}
}

func TestAllDaySimIsNotARace(t *testing.T) {
	f := newOfficialFixture(t, true, allDayEvent("Hyrox Mixed Doubles Sim", 2026, 12, 3))
	a := garminRace(excelWatchStart, 86*60+17)
	if _, err := f.p.Enrich(context.Background(), slog.Default(), a, hrtUser(), f.inputs, false); err != nil {
		t.Fatalf("Enrich: %v", err)
	}
	if n := atomic.LoadInt32(&f.reqs); n != 0 || len(f.created) != 0 {
		t.Errorf("a sim reached the results site: %d requests, %d inputs", n, len(f.created))
	}
}

func TestVenueFromJamesUpcomingTitles(t *testing.T) {
	for in, want := range map[string]string{
		"Hyrox Manchester - Open Men's Singles": "Manchester",
		"Hyrox Glasgow - Mixed Doubles":         "Glasgow",
	} {
		if got := venueFromTitle(in); got != want {
			t.Errorf("venueFromTitle(%q) = %q, want %q", in, got, want)
		}
	}
	if d := divisionFromTitle("Hyrox Manchester - Open Men's Singles", "men"); d.Gender != "men" || d.Doubles || d.Pro {
		t.Errorf("Manchester division = %+v, want men's open singles", d)
	}
	if d := divisionFromTitle("Hyrox Glasgow - Mixed Doubles", "men"); d.Gender != "mixed" || !d.Doubles {
		t.Errorf("Glasgow division = %+v, want mixed doubles", d)
	}
}
