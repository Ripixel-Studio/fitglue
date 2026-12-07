package hybrid_race_tagger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers"
	"github.com/fitglue/server/src/go/pkg/domain/user"
	"github.com/fitglue/server/src/go/pkg/hyrox"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	"github.com/fitglue/server/src/go/pkg/ical"
	pendinginput "github.com/fitglue/server/src/go/pkg/pending_input"
	"github.com/fitglue/server/src/go/pkg/title"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Calendar races: a Hyrox race on the Fitness Events calendar is published at once with
// the watch's data, and upgraded with the official result from results.hyrox.com when it
// is posted. There is never a prompt: the first run either finds the result (usually not,
// it takes hours) or leaves a placeholder section and a non-blocking, auto-populated
// pending input that the pipeline's Hyrox checker resolves with OfficialInputData, which
// arrives in EnrichResume.

// Config keys (the tagger's typed_config):
//
//   - race_calendar_url: the Fitness Events iCal feed. Unset → no calendar races.
//   - results_name: "Surname|Firstname" as the results site lists the athlete.
//   - results_gender: "men" or "women"; the division's gender when the event title has none.
const (
	configRaceCalendarURL = "race_calendar_url"
	configResultsName     = "results_name"
	configResultsGender   = "results_gender"
)

// Exported for the pipeline's Hyrox checker (internal/pipeline/hyrox_checker.go), which
// finds the official-results inputs and the athlete's name on the results site.
const (
	// ProviderID is the tagger's EnricherProviderId on its pending inputs.
	ProviderID = "hybrid_race_tagger"
	// OfficialKind is the official-results input's ProviderMetadata "kind".
	OfficialKind        = officialKind
	ConfigResultsName   = configResultsName
	ConfigResultsGender = configResultsGender
)

const (
	officialSectionHeader = "⏱️ Official results:"
	officialPlaceholder   = officialSectionHeader + " waiting for HYROX to publish…"

	// officialKind marks the tagger's official-results pending input (ProviderMetadata
	// "kind"), as against the race_selection one.
	officialKind = "official_results"
	// officialIDSuffix keys the official input's stable ID apart from race_selection's.
	officialIDSuffix = "hybrid_race_tagger:official"

	officialDeadline = 48 * time.Hour
	// calendarMinOverlap: the activity must overlap the race event by this much, so a
	// warm-up that ends at (or just after) the gun is not taken as the race.
	calendarMinOverlap = 10 * time.Minute
	// minRaceDuration: nobody finishes a Hyrox in under ~53 minutes (the world record), so a
	// shorter recording on race day is a warm-up, a shake-out or a class, never the race.
	// It matters most for all-day calendar entries, which cover every activity that day.
	minRaceDuration = 45 * time.Minute
	// gunWindow bounds the watch-start → start-mat adjustment.
	gunWindow   = 15 * time.Minute
	httpTimeout = 15 * time.Second
)

// Keys of the official input's InputData (written by OfficialInputData).
const (
	inputOfficialBlock = "official_block"
	inputTitle         = "title"
	inputStartClock    = "start_clock" // the gun's time of day in London, "15:04:05"
)

var london = func() *time.Location {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return time.UTC
	}
	return loc
}()

func (p *HybridRaceTaggerProvider) icalReader() *ical.Reader {
	if p.ical != nil {
		return p.ical
	}
	p.defaultsOnce.Do(p.initDefaults)
	return p.defaultIcal
}

func (p *HybridRaceTaggerProvider) resultsClient() *hyroxresults.Client {
	if p.results != nil {
		return p.results
	}
	p.defaultsOnce.Do(p.initDefaults)
	return p.defaultResults
}

func (p *HybridRaceTaggerProvider) initDefaults() {
	p.defaultIcal = ical.Default() // one feed cache shared with ical_title
	p.defaultResults = &hyroxresults.Client{HTTP: &http.Client{Timeout: httpTimeout}}
}

// notARaceWords in an event title mean a Hyrox class, a sim, training or spectating.
var notARaceWords = []string{"class", "sim", "simulation", "training", "mock", "practice"}

func titleWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) }) {
		out[f] = true
	}
	return out
}

// isHyroxRaceTitle: the title names Hyrox and nothing that makes it a class, a sim,
// training or spectating ("spectat*").
func isHyroxRaceTitle(summary string) bool {
	w := titleWords(summary)
	if !w["hyrox"] {
		return false
	}
	for _, nw := range notARaceWords {
		if w[nw] {
			return false
		}
	}
	for word := range w {
		if strings.HasPrefix(word, "spectat") {
			return false
		}
	}
	return true
}

// activityWindow is the activity's recorded [start, end].
func activityWindow(a *pbactivity.StandardizedActivity) (time.Time, time.Time, bool) {
	if len(a.Sessions) == 0 {
		return time.Time{}, time.Time{}, false
	}
	s := a.Sessions[0]
	ts := s.StartTime
	if ts == nil {
		ts = a.StartTime
	}
	if ts == nil || s.TotalElapsedTime <= 0 {
		return time.Time{}, time.Time{}, false
	}
	start := ts.AsTime()
	return start, start.Add(time.Duration(s.TotalElapsedTime * float64(time.Second))), true
}

// calendarRace finds the Hyrox race on the calendar at url that the activity records: an
// event whose title names Hyrox (not a class, sim, training or spectating) and that the
// activity overlaps by calendarMinOverlap. The division comes from the title (Singles /
// Open → open, Pro, Doubles, Pro Doubles, Mixed Doubles), with gender ("men"/"women",
// results_gender) when the title names none. A relay is not taken: a relay leg is not a
// whole race, and its result is the team's. A feed error (*ical.RateLimitError on a
// 429/503) is returned for the caller to retry.
func calendarRace(ctx context.Context, r *ical.Reader, url string, a *pbactivity.StandardizedActivity, gender string) (*ical.Event, hyrox.Division, bool, error) {
	start, end, ok := activityWindow(a)
	if !ok || url == "" || end.Sub(start) < minRaceDuration {
		return nil, hyrox.Division{}, false, nil
	}
	events, err := r.Overlapping(ctx, url, start, end, calendarMinOverlap)
	if err != nil {
		return nil, hyrox.Division{}, false, err
	}
	if ev, ok := firstHyroxRace(events); ok {
		return ev, divisionFromTitle(ev.Summary, gender), true, nil
	}
	// No timed race: an all-day entry on the race day (how most races go in the calendar,
	// e.g. "Hyrox Manchester - Open Men's Singles" on 30 Jan 2027). The results lookup
	// still has to find James's own start within a few minutes of the activity's.
	allDay, err := r.AllDayOn(ctx, url, start)
	if err != nil {
		return nil, hyrox.Division{}, false, err
	}
	if ev, ok := firstHyroxRace(allDay); ok {
		return ev, divisionFromTitle(ev.Summary, gender), true, nil
	}
	return nil, hyrox.Division{}, false, nil
}

// firstHyroxRace is the first event titled as a Hyrox race that is not a relay.
func firstHyroxRace(events []ical.Event) (*ical.Event, bool) {
	for i := range events {
		ev := events[i]
		if isHyroxRaceTitle(ev.Summary) && !titleWords(ev.Summary)["relay"] {
			return &ev, true
		}
	}
	return nil, false
}

// divisionFromTitle reads the division words of an event title; a title without a
// gender takes gender ("men" when empty).
func divisionFromTitle(summary, gender string) hyrox.Division {
	w := titleWords(summary)
	doubles := w["doubles"] || w["double"] || w["pairs"] || w["pair"]
	pro := w["pro"]
	g := strings.ToLower(strings.TrimSpace(gender))
	switch {
	case w["mixed"]:
		g, doubles = "mixed", true
	case w["women"] || w["womens"] || w["female"] || w["ladies"]:
		g = "women"
	case w["men"] || w["mens"] || w["male"]:
		g = "men"
	case g != "women":
		g = "men"
	}
	if g == "mixed" {
		pro = false // Mixed Pro Doubles is not modelled.
	}
	for _, d := range hyrox.Divisions {
		if d.Gender == g && d.Doubles == doubles && d.Pro == pro {
			return d
		}
	}
	d, _ := hyrox.DivisionByKey("men_open")
	return d
}

// divisionPrefix is the results site's event-code prefix for a division.
func divisionPrefix(d hyrox.Division) string {
	switch {
	case d.Doubles && d.Pro:
		return "HDP_"
	case d.Doubles:
		return "HD_"
	case d.Pro:
		return "HPRO_"
	default:
		return "H_"
	}
}

// divisionLine is the block's "Division:" value, in ROXFIT's words ("Open Men", "Pro
// Doubles Women", "Doubles Mixed"), which hyrox.ParseDivision and title.HyroxRace read.
func divisionLine(d hyrox.Division) string {
	var parts []string
	if d.Pro {
		parts = append(parts, "Pro")
	}
	if d.Doubles {
		parts = append(parts, "Doubles")
	}
	if len(parts) == 0 {
		parts = append(parts, "Open")
	}
	switch d.Gender {
	case "women":
		parts = append(parts, "Women")
	case "mixed":
		parts = append(parts, "Mixed")
	default:
		parts = append(parts, "Men")
	}
	return strings.Join(parts, " ")
}

// venueExtraWords are division words hyrox.EventName keeps.
var venueExtraWords = map[string]bool{"singles": true, "pairs": true, "pair": true, "individual": true, "women's": true, "men's": true}

// venueFromTitle is the venue an event title names: "Hyrox London ExCEL - Singles" →
// "London ExCEL".
func venueFromTitle(summary string) string {
	var kept []string
	for _, f := range strings.Fields(hyrox.EventName(summary)) {
		if !venueExtraWords[strings.ToLower(f)] {
			kept = append(kept, f)
		}
	}
	return strings.Join(kept, " ")
}

// officialFromResult turns a results-site result into official splits with exact start
// offsets from the race replay (each Mat.At is from the race start; see matOffsets). If
// any mat is missing or out of order no segment gets an offset (the block has no
// "(at …)" and the summary falls back to back-to-back starts); durations are always the
// summary table's.
func officialFromResult(r *hyroxresults.Result) (hyrox.Splits, hyrox.Ranks) {
	offsets, exact := matOffsets(r.Mats)
	out := hyrox.Splits{Source: hyrox.SourceOfficial, RoxzoneSeconds: r.Roxzone.Seconds()}
	for i := 0; i < 8; i++ {
		run := hyrox.Segment{Key: hyrox.RunKey(i + 1), Label: "Run " + strconv.Itoa(i+1), IsRun: true, Seconds: r.Runs[i].Seconds()}
		st := hyrox.Stations[i]
		station := hyrox.Segment{Key: st.Key, Label: st.Label, Seconds: r.Stations[i].Seconds()}
		if exact {
			run.StartOffsetSeconds, run.HasOffset = offsets[2*i].Seconds(), true
			station.StartOffsetSeconds, station.HasOffset = offsets[2*i+1].Seconds(), true
		}
		out.Segments = append(out.Segments, run, station)
	}
	return out, hyrox.Ranks{Overall: r.OverallRank, AgeGroup: r.AgeGroupRank}
}

// matOffsets walks the replay mats in order: Run 1 starts at the gun, station n at its
// "<station> In" mat, Run n (n > 1) at the first "Rox Out" after station n-1's In. ok is
// true only when all sixteen are found and strictly increasing; a missed or doubled chip
// read then yields no offsets at all rather than shifted ones.
func matOffsets(mats []hyroxresults.Mat) (offsets [16]time.Duration, ok bool) {
	var found [16]bool
	found[0] = true
	last := -1 // the station whose In mat was crossed most recently
	for _, m := range mats {
		switch {
		case m.Label == "Rox Out":
			if last >= 0 && last < 7 && !found[2*(last+1)] {
				offsets[2*(last+1)], found[2*(last+1)] = m.At, true
			}
		case strings.HasSuffix(m.Label, " In"):
			key := hyrox.StationKey(strings.TrimSuffix(m.Label, " In"))
			for i, st := range hyrox.Stations {
				if key != "" && st.Key == key {
					if !found[2*i+1] {
						offsets[2*i+1], found[2*i+1] = m.At, true
					}
					last = i
					break
				}
			}
		}
	}
	for i := range offsets {
		if !found[i] || (i > 0 && offsets[i] <= offsets[i-1]) {
			return [16]time.Duration{}, false
		}
	}
	return offsets, true
}

// officialTitle is the canonical race title: "Hyrox Open Men's Solo - London Excel -
// 01:26:08". The event name is the results site's race name without its year.
func officialTitle(r *hyroxresults.Result, d hyrox.Division) string {
	event := strings.TrimSpace(r.Race)
	if f := strings.Fields(event); len(f) > 1 {
		if y, err := strconv.Atoi(f[0]); err == nil && y > 1900 {
			event = strings.Join(f[1:], " ")
		}
	}
	race, ok := title.HyroxRace(divisionLine(d), event+" - "+title.Clock(r.Total))
	if !ok {
		return ""
	}
	return race.String()
}

// OfficialInputData is the official-results pending input's InputData once the result is
// in: the official block (the description section), the race title and the gun's time of
// day. The Hyrox checker submits it; EnrichResume applies it.
func OfficialInputData(r *hyroxresults.Result, d hyrox.Division) map[string]string {
	splits, ranks := officialFromResult(r)
	sc := int(r.StartClock / time.Second)
	return map[string]string{
		inputOfficialBlock: hyrox.FormatOfficialBlock(divisionLine(d), splits, ranks, r.URL),
		inputTitle:         officialTitle(r, d),
		inputStartClock:    fmt.Sprintf("%02d:%02d:%02d", sc/3600, sc/60%60, sc%60),
	}
}

// raceStart is when the race began for the activity: the gun (start mat) on the
// activity's day, when it lies within gunWindow of the watch start (the watch is started
// a moment before or after the mat: 09:30:24 vs 09:30:26); else the watch start.
func raceStart(sessionStart *timestamppb.Timestamp, startClock string) *timestamppb.Timestamp {
	if sessionStart == nil || startClock == "" {
		return sessionStart
	}
	secs, ok := hyrox.ParseClock(startClock)
	if !ok {
		return sessionStart
	}
	watch := sessionStart.AsTime()
	local := watch.In(london)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, london)
	gun := day.Add(time.Duration(secs) * time.Second)
	if d := gun.Sub(watch); d > gunWindow || d < -gunWindow {
		return sessionStart
	}
	return timestamppb.New(gun)
}

// applyOfficial publishes the official result on the activity: the official block as a
// replaceable section (the header line keeps it one block, so the waiting placeholder is
// replaced in place on destinations), the official title, and the race summary with exact
// segment starts. The watch's laps are left alone.
func (p *HybridRaceTaggerProvider) applyOfficial(activity *pbactivity.StandardizedActivity, div hyrox.Division, data map[string]string) (*providers.EnrichmentResult, error) {
	if len(activity.Sessions) == 0 {
		return nil, fmt.Errorf("activity has no sessions")
	}
	block := strings.TrimRight(data[inputOfficialBlock], "\n")
	official, ok := parseOfficialSplits(block)
	if !ok {
		return nil, fmt.Errorf("official_block has no split times")
	}
	preset, ok := GetPreset(div.PresetID)
	if !ok {
		return nil, fmt.Errorf("unknown preset: %s", div.PresetID)
	}
	session := activity.Sessions[0]
	results, sets := stationsFromOfficialSplits(official, preset, raceStart(session.StartTime, data[inputStartClock]))
	summary := generateHybridSummary(results)
	session.StrengthSets = append(session.StrengthSets, sets...)
	return &providers.EnrichmentResult{
		Description:   officialSectionHeader + "\n" + block,
		SectionHeader: officialSectionHeader,
		Name:          data[inputTitle],
		ActivityType:  pbactivity.ActivityType_ACTIVITY_TYPE_WORKOUT,
		Tags:          []string{strings.ToUpper(preset.RaceType)},
		ExcludeEnrichers: []pbplugin.EnricherProviderType{
			pbplugin.EnricherProviderType_ENRICHER_PROVIDER_PACE_SUMMARY,
		},
		HybridRaceSummary: summary,
		Metadata: map[string]string{
			"status":           "success",
			"preset":           preset.Name,
			"race_type":        preset.RaceType,
			"split_source":     "official_results",
			"strength_sets":    fmt.Sprintf("%d", len(sets)),
			"summary_segments": fmt.Sprintf("%d", len(summary.Segments)),
			"roxzone_seconds":  fmt.Sprintf("%.0f", official.RoxzoneSeconds),
		},
	}, nil
}

// officialResume applies a completed official-results input.
func (p *HybridRaceTaggerProvider) officialResume(activity *pbactivity.StandardizedActivity, in *pbpipeline.PendingInput) (*providers.EnrichmentResult, error) {
	if in.InputData[inputOfficialBlock] == "" {
		return nil, fmt.Errorf("missing official_block in pending input")
	}
	div, ok := hyrox.DivisionByKey(in.ProviderMetadata["division_key"])
	if !ok {
		div, ok = hyrox.ParseDivision(hyrox.OfficialDivision(in.InputData[inputOfficialBlock]))
		if !ok {
			return nil, fmt.Errorf("official input names no division")
		}
	}
	return p.applyOfficial(activity, div, in.InputData)
}

// calendarCandidate: a hybrid-looking activity, a workout/class, or any run is looked up
// on the calendar. Runs matter: Garmin records a Hyrox as running/indoor_running ("Indoor
// Track"), which reaches FitGlue as a Strava Run. Only a matching Hyrox race event changes
// anything, so ordinary runs are untouched (the feed is cached for 5 min).
func calendarCandidate(a *pbactivity.StandardizedActivity) bool {
	switch a.Type {
	case pbactivity.ActivityType_ACTIVITY_TYPE_RUN,
		pbactivity.ActivityType_ACTIVITY_TYPE_TRAIL_RUN,
		pbactivity.ActivityType_ACTIVITY_TYPE_VIRTUAL_RUN,
		pbactivity.ActivityType_ACTIVITY_TYPE_WORKOUT,
		pbactivity.ActivityType_ACTIVITY_TYPE_CROSSFIT,
		pbactivity.ActivityType_ACTIVITY_TYPE_HIGH_INTENSITY_INTERVAL_TRAINING:
		return true
	}
	return looksLikeHybridRace(a)
}

// enrichCalendarRace handles an activity that records a Hyrox race on the calendar.
// handled is false when there is no such race (or it is not configured): today's path.
// A calendar feed error retries the activity later (RetryableError, the feed's
// Retry-After or ical.DefaultRateLimitBackoff); on the last attempt (doNotRetry) it falls
// back to today's path.
func (p *HybridRaceTaggerProvider) enrichCalendarRace(ctx context.Context, logger *slog.Logger, activity *pbactivity.StandardizedActivity, usr *user.Record, inputs map[string]string, doNotRetry bool) (*providers.EnrichmentResult, bool, error) {
	url := strings.TrimSpace(inputs[configRaceCalendarURL])
	if url == "" || !calendarCandidate(activity) {
		return nil, false, nil
	}
	surname, firstname, _ := strings.Cut(inputs[configResultsName], "|")
	surname, firstname = strings.TrimSpace(surname), strings.TrimSpace(firstname)
	if surname == "" || firstname == "" {
		logger.Warn("hybrid_race_tagger: race_calendar_url set without results_name (\"Surname|Firstname\"); calendar races off")
		return nil, false, nil
	}
	ev, div, ok, err := calendarRace(ctx, p.icalReader(), url, activity, inputs[configResultsGender])
	if err != nil {
		if doNotRetry {
			logger.Warn("hybrid_race_tagger: race calendar unavailable on the last attempt; not a calendar race", "error", err)
			return nil, false, nil
		}
		after := ical.DefaultRateLimitBackoff
		var rl *ical.RateLimitError
		if errors.As(err, &rl) && rl.RetryAfter > 0 {
			after = rl.RetryAfter
		}
		logger.Warn("hybrid_race_tagger: race calendar unavailable; retrying", "error", err, "retry_after", after)
		return nil, true, providers.NewRetryableError(err, after, "race calendar unavailable")
	}
	if !ok {
		return nil, false, nil
	}
	start, _, _ := activityWindow(activity)
	logger.Info("hybrid_race_tagger: activity records a calendar race",
		"event", ev.Summary, "division", div.Key)

	officialID := pendinginput.GenerateID(activity.Source.String(), activity.ExternalId, officialIDSuffix)
	waiting := false
	if p.service != nil {
		if existing, err := p.service.DB.GetPendingInput(ctx, usr.UserId, officialID); err == nil && existing != nil {
			switch existing.Status {
			case pbpipeline.PendingInput_STATUS_COMPLETED:
				logger.Info("hybrid_race_tagger: re-applying the completed official result")
				res, err := p.officialResume(activity, existing)
				return res, true, err
			case pbpipeline.PendingInput_STATUS_WAITING:
				waiting = true
			}
		}
	}

	venue := venueFromTitle(ev.Summary)
	result, err := p.resultsClient().Find(ctx, hyroxresults.Query{
		Date:           ev.Start.In(london),
		Venue:          venue,
		DivisionPrefix: divisionPrefix(div),
		Surname:        surname,
		Firstname:      firstname,
		ActivityStart:  start,
	})
	if err == nil {
		res, err := p.applyOfficial(activity, div, OfficialInputData(result, div))
		return res, true, err
	}
	if !errors.Is(err, hyroxresults.ErrNotPosted) {
		logger.Warn("hybrid_race_tagger: official results lookup failed; waiting as if not posted", "error", err)
	}

	preset, _ := GetPreset(div.PresetID)
	res := &providers.EnrichmentResult{
		Description:   officialPlaceholder,
		SectionHeader: officialSectionHeader,
		ActivityType:  pbactivity.ActivityType_ACTIVITY_TYPE_WORKOUT,
		Tags:          []string{strings.ToUpper(preset.RaceType)},
		ExcludeEnrichers: []pbplugin.EnricherProviderType{
			pbplugin.EnricherProviderType_ENRICHER_PROVIDER_PACE_SUMMARY,
		},
		Metadata: map[string]string{
			"status":                 "pending",
			"preset":                 preset.Name,
			"race_type":              preset.RaceType,
			"official_results_state": "WAITING",
		},
	}
	if waiting {
		return res, true, nil
	}
	if p.service == nil {
		logger.Warn("hybrid_race_tagger: no service to record the official-results wait")
		return res, true, nil
	}
	linked := inputs["activity_id"]
	if linked == "" {
		logger.Error("hybrid_race_tagger: activity_id not in inputs - orchestrator bug")
		return nil, true, fmt.Errorf("activity_id not provided in enricher inputs")
	}
	deadline := time.Now().Add(officialDeadline)
	now := timestamppb.Now()
	in := &pbpipeline.PendingInput{
		ActivityId:                 officialID,
		UserId:                     usr.UserId,
		Status:                     pbpipeline.PendingInput_STATUS_WAITING,
		RequiredFields:             []string{inputOfficialBlock},
		AutoPopulated:              true,
		ContinuedWithoutResolution: true,
		EnricherProviderId:         p.Name(),
		AutoDeadline:               timestamppb.New(deadline),
		LinkedActivityId:           linked,
		PipelineId:                 inputs["pipeline_id"],
		ProviderMetadata: map[string]string{
			"kind":                 officialKind,
			"calendar_title":       ev.Summary,
			"calendar_start":       ev.Start.UTC().Format(time.RFC3339),
			"venue":                venue,
			"division_prefix":      divisionPrefix(div),
			"division_key":         div.Key,
			"activity_start":       start.UTC().Format(time.RFC3339),
			"source_activity_id":   activity.ExternalId,
			"source_activity_type": activity.Source.String(),
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := p.service.DB.CreatePendingInput(ctx, usr.UserId, in); err != nil {
		logger.Warn("hybrid_race_tagger: failed to create the official-results input", "error", err)
		res.Metadata["official_results_input_error"] = err.Error()
	} else {
		res.Metadata["official_results_input_created"] = "true"
		res.Metadata["official_results_deadline"] = deadline.Format(time.RFC3339)
	}
	return res, true, nil
}
