// nolint:proto-json
package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fitglue/server/src/go/internal/infra"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	"github.com/fitglue/server/src/go/pkg/hyroxresults/resultstest"
	"github.com/fitglue/server/src/go/pkg/testing/mocks"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
	pbsvc "github.com/fitglue/server/src/go/pkg/types/pb/services/pipeline"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// officialInput is the WAITING input the tagger leaves for a calendar race at ExCeL
// (official_results.go): the shape the checker reads.
func officialInput(id string, deadline time.Time) *pbpipeline.PendingInput {
	return &pbpipeline.PendingInput{
		ActivityId:                 id,
		UserId:                     "u1",
		Status:                     pbpipeline.PendingInput_STATUS_WAITING,
		RequiredFields:             []string{"official_block"},
		AutoPopulated:              true,
		ContinuedWithoutResolution: true,
		EnricherProviderId:         "hybrid_race_tagger",
		AutoDeadline:               timestamppb.New(deadline),
		LinkedActivityId:           "act-1",
		PipelineId:                 "p1",
		ProviderMetadata: map[string]string{
			"kind":            "official_results",
			"calendar_title":  "Hyrox London ExCEL - Singles",
			"calendar_start":  "2026-12-03T09:00:00Z",
			"venue":           "London ExCEL",
			"division_prefix": "H_",
			"division_key":    "men_open",
			"activity_start":  "2026-12-03T09:30:24Z",
		},
	}
}

type checkerRig struct {
	db        *mocks.MockDatabase
	srv       *resultstest.Server
	checker   *HyroxChecker
	submitted []*pbsvc.SubmitInputRequest
	updates   []map[string]interface{}
	created   int
	cfgCalls  []string
	listCalls int32
}

func newCheckerRig(t *testing.T, opts resultstest.Options, inputs ...*pbpipeline.PendingInput) *checkerRig {
	t.Helper()
	r := &checkerRig{srv: resultstest.New(t, opts)}
	var mu sync.Mutex
	r.db = &mocks.MockDatabase{
		ListPendingInputsByEnricherFunc: func(_ context.Context, enricherId string, status pbpipeline.PendingInput_Status) ([]*pbpipeline.PendingInput, error) {
			atomic.AddInt32(&r.listCalls, 1)
			if status != pbpipeline.PendingInput_STATUS_WAITING {
				t.Errorf("listed status %v, want WAITING", status)
			}
			var out []*pbpipeline.PendingInput
			for _, in := range inputs {
				if in.EnricherProviderId == enricherId && in.Status == status {
					out = append(out, in)
				}
			}
			return out, nil
		},
		UpdatePendingInputFunc: func(_ context.Context, _ string, _ string, data map[string]interface{}) error {
			mu.Lock()
			defer mu.Unlock()
			r.updates = append(r.updates, data)
			return nil
		},
		CreatePendingInputFunc: func(_ context.Context, _ string, _ *pbpipeline.PendingInput) error {
			r.created++
			return nil
		},
	}
	cfg := func(userID, pipelineID string) (string, string) {
		r.cfgCalls = append(r.cfgCalls, userID+"/"+pipelineID)
		return "King|James", "men"
	}
	r.checker = NewHyroxChecker(r.db, nil, &hyroxresults.Client{BaseURL: r.srv.URL}, cfg, infra.NewLogger())
	r.checker.submit = func(_ context.Context, req *pbsvc.SubmitInputRequest) error {
		r.submitted = append(r.submitted, req)
		return nil
	}
	return r
}

func TestHyroxChecker_ResultReady_Submits(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: true}, officialInput("in-1", time.Now().Add(40*time.Hour)))
	checked, resolved, expired, err := r.checker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if checked != 1 || resolved != 1 || expired != 0 {
		t.Fatalf("checked/resolved/expired = %d/%d/%d, want 1/1/0", checked, resolved, expired)
	}
	if len(r.submitted) != 1 {
		t.Fatalf("submitted %d, want 1", len(r.submitted))
	}
	req := r.submitted[0]
	if req.UserId != "u1" || req.PendingInputId != "in-1" {
		t.Errorf("submitted to %s/%s", req.UserId, req.PendingInputId)
	}
	block := req.InputData["official_block"]
	if !strings.Contains(block, "Wall Ball: 9:14") || !strings.Contains(block, "Roxzone: 14:48") || !strings.Contains(block, "Overall Rank: 765") {
		t.Errorf("official_block lacks the result:\n%s", block)
	}
	if !strings.Contains(req.InputData["title"], "01:26:08") {
		t.Errorf("title %q lacks the total", req.InputData["title"])
	}
	if req.InputData["start_clock"] != "09:30:26" {
		t.Errorf("start_clock %q, want 09:30:26", req.InputData["start_clock"])
	}
	if len(r.cfgCalls) != 1 || r.cfgCalls[0] != "u1/p1" {
		t.Errorf("cfg calls %v, want [u1/p1]", r.cfgCalls)
	}
	if len(r.updates) != 0 || r.created != 0 {
		t.Errorf("updates %v created %d: the submit is the only write", r.updates, r.created)
	}
}

func TestHyroxChecker_NotPosted_Untouched(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: false}, officialInput("in-1", time.Now().Add(40*time.Hour)))
	checked, resolved, expired, err := r.checker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if checked != 1 || resolved != 0 || expired != 0 {
		t.Fatalf("checked/resolved/expired = %d/%d/%d, want 1/0/0", checked, resolved, expired)
	}
	if len(r.submitted) != 0 || len(r.updates) != 0 || r.created != 0 {
		t.Errorf("not posted must leave the input alone: submitted %d updates %v created %d", len(r.submitted), r.updates, r.created)
	}
}

func TestHyroxChecker_ServerError_StaysWaiting(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: true, SearchStatus: 503}, officialInput("in-1", time.Now().Add(40*time.Hour)))
	checked, resolved, expired, err := r.checker.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("a results-site error is not a run error: %v", err)
	}
	if checked != 1 || resolved != 0 || expired != 0 {
		t.Fatalf("checked/resolved/expired = %d/%d/%d, want 1/0/0", checked, resolved, expired)
	}
	if len(r.submitted) != 0 || len(r.updates) != 0 {
		t.Errorf("an error must leave the input WAITING: submitted %d updates %v", len(r.submitted), r.updates)
	}
}

func TestHyroxChecker_DeadlinePassed_ExpiresQuietly(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: true}, officialInput("in-1", time.Now().Add(-time.Minute)))
	checked, resolved, expired, err := r.checker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if checked != 1 || resolved != 0 || expired != 1 {
		t.Fatalf("checked/resolved/expired = %d/%d/%d, want 1/0/1", checked, resolved, expired)
	}
	if len(r.submitted) != 0 || r.created != 0 {
		t.Errorf("expiry submits nothing and makes no new input: submitted %d created %d", len(r.submitted), r.created)
	}
	if r.srv.Requests() != 0 {
		t.Errorf("expiry looked the result up (%d requests)", r.srv.Requests())
	}
	if len(r.updates) != 1 {
		t.Fatalf("updates %v, want one", r.updates)
	}
	u := r.updates[0]
	meta, _ := u["provider_metadata"].(map[string]interface{})
	if meta["official_results_state"] != "EXPIRED" {
		t.Errorf("update %v does not mark official_results_state EXPIRED", u)
	}
	// No prompt: it is not turned into a manual-entry form (parkrun drops auto_populated).
	if v, ok := u["auto_populated"]; ok && v == false {
		t.Errorf("expiry made the input a prompt: %v", u)
	}
	if s, ok := u["status"]; ok && s != int32(pbpipeline.PendingInput_STATUS_WAITING) {
		t.Errorf("expiry changed status to %v", s)
	}
}

func TestHyroxChecker_OnlyOfficialResultsInputs(t *testing.T) {
	parkrun := &pbpipeline.PendingInput{
		ActivityId: "pr-1", UserId: "u1", Status: pbpipeline.PendingInput_STATUS_WAITING,
		EnricherProviderId: "parkrun", AutoDeadline: timestamppb.New(time.Now().Add(-time.Hour)),
		ProviderMetadata: map[string]string{"kind": "official_results"},
	}
	raceSelection := officialInput("rs-1", time.Now().Add(-time.Hour))
	raceSelection.ProviderMetadata = map[string]string{"race_type": "hyrox"}
	alreadyExpired := officialInput("ex-1", time.Now().Add(-time.Hour))
	alreadyExpired.ProviderMetadata["official_results_state"] = "EXPIRED"

	r := newCheckerRig(t, resultstest.Options{Posted: true}, parkrun, raceSelection, alreadyExpired)
	checked, resolved, expired, err := r.checker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if checked != 0 || resolved != 0 || expired != 0 {
		t.Fatalf("checked/resolved/expired = %d/%d/%d, want 0/0/0", checked, resolved, expired)
	}
	if len(r.submitted) != 0 || len(r.updates) != 0 || r.srv.Requests() != 0 {
		t.Errorf("touched a non-official input: submitted %d updates %v requests %d", len(r.submitted), r.updates, r.srv.Requests())
	}
}

func TestHyroxChecker_NoResultsName_Skips(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: true}, officialInput("in-1", time.Now().Add(40*time.Hour)))
	r.checker.cfg = func(string, string) (string, string) { return "", "" }
	if _, resolved, _, err := r.checker.RunOnce(context.Background()); err != nil || resolved != 0 {
		t.Fatalf("resolved %d err %v", resolved, err)
	}
	if r.srv.Requests() != 0 || len(r.submitted) != 0 || len(r.updates) != 0 {
		t.Errorf("no name: must not search or write (requests %d)", r.srv.Requests())
	}
}

func TestHyroxChecker_DryRun_WritesNothing(t *testing.T) {
	ready := officialInput("in-1", time.Now().Add(40*time.Hour))
	late := officialInput("in-2", time.Now().Add(-time.Hour))
	r := newCheckerRig(t, resultstest.Options{Posted: true}, ready, late)
	var seen []string
	r.checker.DryRun = func(in *pbpipeline.PendingInput, action string, data map[string]string) {
		seen = append(seen, in.ActivityId+":"+action)
		if action == "submit" && !strings.Contains(data["official_block"], "Roxzone: 14:48") {
			t.Errorf("dry-run block %q", data["official_block"])
		}
	}
	checked, resolved, expired, err := r.checker.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if checked != 2 || resolved != 1 || expired != 1 {
		t.Fatalf("checked/resolved/expired = %d/%d/%d, want 2/1/1", checked, resolved, expired)
	}
	if len(r.submitted) != 0 || len(r.updates) != 0 {
		t.Errorf("dry run wrote: submitted %d updates %v", len(r.submitted), r.updates)
	}
	if strings.Join(seen, ",") != "in-1:submit,in-2:expire" {
		t.Errorf("dry-run reports %v", seen)
	}
}

// The real submit path: an enricher-created input has no OriginalPayloadUri, so
// Service.SubmitInput finds the original payload through the run for LinkedActivityId,
// marks the input COMPLETED with the official data and publishes the resume.
func TestHyroxChecker_SubmitsThroughService(t *testing.T) {
	srv := resultstest.New(t, resultstest.Options{Posted: true})
	in := officialInput("in-1", time.Now().Add(40*time.Hour))

	store := NewMockStore()
	store.PendingInputs["u1_in-1"] = in
	store.Runs["u1_run-1"] = &pbpipeline.PipelineRun{
		Id: "run-1", ActivityId: "act-1", OriginalPayloadUri: "gs://bucket/run-1.json",
	}
	payload, _ := json.Marshal(map[string]interface{}{"userId": "u1", "pipelineId": "p1"})
	publisher := &MockPublisher{}
	svc := NewService(store, publisher, &MockBlobStore{Blobs: map[string][]byte{"gs://bucket/run-1.json": payload}}, mockLogger{}, nil)

	db := &mocks.MockDatabase{
		ListPendingInputsByEnricherFunc: func(context.Context, string, pbpipeline.PendingInput_Status) ([]*pbpipeline.PendingInput, error) {
			return []*pbpipeline.PendingInput{in}, nil
		},
	}
	c := NewHyroxChecker(db, svc, &hyroxresults.Client{BaseURL: srv.URL},
		func(string, string) (string, string) { return "King|James", "men" }, infra.NewLogger())
	if _, resolved, _, err := c.RunOnce(context.Background()); err != nil || resolved != 1 {
		t.Fatalf("resolved %d err %v", resolved, err)
	}

	got := store.PendingInputs["u1_in-1"]
	if got.Status != pbpipeline.PendingInput_STATUS_COMPLETED {
		t.Errorf("input status %v, want COMPLETED", got.Status)
	}
	if !strings.Contains(got.InputData["official_block"], "Roxzone: 14:48") {
		t.Errorf("stored official_block %q", got.InputData["official_block"])
	}
	if len(publisher.PublishedEvents) != 1 {
		t.Fatalf("published %d resume events, want 1", len(publisher.PublishedEvents))
	}
	var resumed map[string]interface{}
	if err := json.Unmarshal(publisher.PublishedEvents[0].Data(), &resumed); err != nil {
		t.Fatal(err)
	}
	if resumed["isResume"] != true || resumed["resumePendingInputId"] != "in-1" ||
		resumed["activityId"] != "act-1" || resumed["pipelineExecutionId"] != "run-1" {
		t.Errorf("resume payload %v", resumed)
	}
}

func TestHyroxChecker_Loop_FirstPassThenEvery(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: false})
	r.checker.firstDelay = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.checker.Loop(ctx, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&r.listCalls) < 3 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	<-done
	if n := atomic.LoadInt32(&r.listCalls); n < 3 {
		t.Fatalf("loop ran %d passes, want >= 3", n)
	}
}

func TestHyroxChecker_LoopDefaultsFirstPassToAMinute(t *testing.T) {
	c := NewHyroxChecker(&mocks.MockDatabase{}, nil, &hyroxresults.Client{}, nil, infra.NewLogger())
	if c.firstDelay != time.Minute {
		t.Errorf("first pass after %v, want 1m", c.firstDelay)
	}
}

func TestHyroxResultsConfig_ReadsTheTaggersTypedConfig(t *testing.T) {
	db := &mocks.MockDatabase{
		GetUserPipelinesFunc: func(_ context.Context, userID string) ([]*pbpipeline.PipelineConfig, error) {
			if userID != "u1" {
				t.Errorf("pipelines for %q", userID)
			}
			return []*pbpipeline.PipelineConfig{
				{Id: "other", Enrichers: []*pbpipeline.EnricherConfig{{
					ProviderType: pbplugin.EnricherProviderType_ENRICHER_PROVIDER_HYBRID_RACE_TAGGER,
					TypedConfig:  map[string]string{"results_name": "Wrong|Person"},
				}}},
				{Id: "p1", Enrichers: []*pbpipeline.EnricherConfig{
					{ProviderType: pbplugin.EnricherProviderType_ENRICHER_PROVIDER_PARKRUN, TypedConfig: map[string]string{"results_name": "No|Thanks"}},
					{ProviderType: pbplugin.EnricherProviderType_ENRICHER_PROVIDER_HYBRID_RACE_TAGGER,
						TypedConfig: map[string]string{"results_name": "King|James", "results_gender": "men"}},
				}},
			}, nil
		},
	}
	cfg := HyroxResultsConfig(db)
	if name, gender := cfg("u1", "p1"); name != "King|James" || gender != "men" {
		t.Errorf("cfg(u1, p1) = %q %q", name, gender)
	}
	if name, _ := cfg("u1", "missing"); name != "" {
		t.Errorf("cfg for a missing pipeline = %q, want empty", name)
	}
}

// A panic in a pass (here the submit) is logged and the loop carries on to the next
// tick: the checker runs inside the pipeline service, which must not go down with it.
func TestHyroxChecker_Loop_SurvivesAPanickingPass(t *testing.T) {
	r := newCheckerRig(t, resultstest.Options{Posted: true}, officialInput("in-1", time.Now().Add(40*time.Hour)))
	var panics int32
	r.checker.submit = func(context.Context, *pbsvc.SubmitInputRequest) error {
		atomic.AddInt32(&panics, 1)
		panic("boom")
	}
	r.checker.firstDelay = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.checker.Loop(ctx, 5*time.Millisecond); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(&panics) < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	<-done
	if n := atomic.LoadInt32(&panics); n < 2 {
		t.Fatalf("loop ran %d panicking passes, want >= 2 (it must survive the first)", n)
	}
}

// F5: past slowAfter (6 h) since the input was created, an input is looked up at most
// once an hour; the first hours keep the full cadence, and expiry is never held back.
func TestHyroxChecker_OlderInputsHourly(t *testing.T) {
	now := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)
	old := officialInput("in-old", now.Add(40*time.Hour))
	old.CreatedAt = timestamppb.New(now.Add(-7 * time.Hour))
	young := officialInput("in-young", now.Add(40*time.Hour))
	young.CreatedAt = timestamppb.New(now.Add(-2 * time.Hour))
	r := newCheckerRig(t, resultstest.Options{Posted: false}, old, young)
	clock := now
	r.checker.now = func() time.Time { return clock }

	lookups := func() int { return len(r.cfgCalls) }
	r.checker.lastLookup = map[string]time.Time{
		"u1/in-old":   now.Add(-20 * time.Minute),
		"u1/in-young": now.Add(-20 * time.Minute),
	}
	if checked, _, _, _ := r.checker.RunOnce(context.Background()); checked != 1 || lookups() != 1 || r.cfgCalls[0] != "u1/p1" {
		t.Fatalf("7 h old, looked up 20 min ago: checked %d lookups %d; want only the young one", checked, lookups())
	}
	r.checker.lastLookup["u1/in-old"] = now.Add(-61 * time.Minute)
	if checked, _, _, _ := r.checker.RunOnce(context.Background()); checked != 2 || lookups() != 3 {
		t.Fatalf("7 h old, looked up 61 min ago: checked %d lookups %d; want both", checked, lookups())
	}
	// That lookup was recorded: 15 min on it is skipped again.
	clock = now.Add(15 * time.Minute)
	if checked, _, _, _ := r.checker.RunOnce(context.Background()); checked != 1 || lookups() != 4 {
		t.Fatalf("15 min after an hourly lookup: checked %d lookups %d", checked, lookups())
	}
	// Past its deadline a throttled input still expires on the next pass.
	old.AutoDeadline = timestamppb.New(clock.Add(-time.Minute))
	if _, _, expired, _ := r.checker.RunOnce(context.Background()); expired != 1 {
		t.Fatalf("expired %d, want the old input expired despite the hourly cadence", expired)
	}
}
