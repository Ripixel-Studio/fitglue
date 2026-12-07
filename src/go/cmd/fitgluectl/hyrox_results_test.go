package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	shared "github.com/fitglue/server/src/go/pkg"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	"github.com/fitglue/server/src/go/pkg/hyroxresults/resultstest"
	"github.com/fitglue/server/src/go/pkg/testing/mocks"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
	pbsvc "github.com/fitglue/server/src/go/pkg/types/pb/services/pipeline"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func fixtureDeps(t *testing.T, posted bool, open hyroxCheckOpener) hyroxResultsDeps {
	srv := resultstest.New(t, resultstest.Options{Posted: posted})
	return hyroxResultsDeps{
		client:    func() *hyroxresults.Client { return &hyroxresults.Client{BaseURL: srv.URL} },
		openCheck: open,
	}
}

func TestHyroxResultsLookup_PrintsBlockAndTitle(t *testing.T) {
	var out, errOut bytes.Buffer
	deps := fixtureDeps(t, true, nil)
	args := []string{"lookup", "--date", "2026-12-03", "--venue", "London ExCEL", "--division", "H_", "--start", "09:30:24", "--name", "King|James"}
	if err := hyroxResultsCommand(context.Background(), args, &out, &errOut, deps); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	s := out.String()
	for _, want := range []string{"01:26:08", "Open Men", "Wall Ball: 9:14", "Roxzone: 14:48", "Overall Rank: 765", "09:30:26"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
}

func TestHyroxResultsLookup_NotPosted(t *testing.T) {
	var out, errOut bytes.Buffer
	deps := fixtureDeps(t, false, nil)
	args := []string{"lookup", "--date", "2026-12-03", "--venue", "London ExCEL", "--division", "H_", "--start", "09:30:24", "--name", "King|James"}
	if err := hyroxResultsCommand(context.Background(), args, &out, &errOut, deps); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not posted") {
		t.Errorf("output %q", out.String())
	}
}

func TestHyroxResultsLookup_NeedsDateAndVenue(t *testing.T) {
	var out, errOut bytes.Buffer
	deps := fixtureDeps(t, true, nil)
	if err := hyroxResultsCommand(context.Background(), []string{"lookup", "--division", "H_"}, &out, &errOut, deps); err == nil {
		t.Fatal("want an error without --date/--venue/--start")
	}
}

func waitingOfficial() *pbpipeline.PendingInput {
	return &pbpipeline.PendingInput{
		ActivityId: "in-1", UserId: "u1", PipelineId: "p1", LinkedActivityId: "act-1",
		Status: pbpipeline.PendingInput_STATUS_WAITING, EnricherProviderId: "hybrid_race_tagger",
		AutoPopulated: true, AutoDeadline: timestamppb.New(time.Now().Add(24 * time.Hour)),
		ProviderMetadata: map[string]string{
			"kind": "official_results", "calendar_title": "Hyrox London ExCEL - Singles",
			"calendar_start": "2026-12-03T09:00:00Z", "venue": "London ExCEL",
			"division_prefix": "H_", "division_key": "men_open", "activity_start": "2026-12-03T09:30:24Z",
		},
	}
}

func checkDB(t *testing.T, writes *int) *mocks.MockDatabase {
	return &mocks.MockDatabase{
		ListPendingInputsByEnricherFunc: func(context.Context, string, pbpipeline.PendingInput_Status) ([]*pbpipeline.PendingInput, error) {
			return []*pbpipeline.PendingInput{waitingOfficial()}, nil
		},
		UpdatePendingInputFunc: func(context.Context, string, string, map[string]interface{}) error {
			*writes++
			return nil
		},
		GetUserPipelinesFunc: func(context.Context, string) ([]*pbpipeline.PipelineConfig, error) {
			return []*pbpipeline.PipelineConfig{{Id: "p1", Enrichers: []*pbpipeline.EnricherConfig{{
				ProviderType: pbplugin.EnricherProviderType_ENRICHER_PROVIDER_HYBRID_RACE_TAGGER,
				TypedConfig:  map[string]string{"results_name": "King|James", "results_gender": "men"},
			}}}}, nil
		},
	}
}

func TestHyroxResultsCheck_DryRunSubmitsNothing(t *testing.T) {
	var out, errOut bytes.Buffer
	writes, submits := 0, 0
	var opened *hyroxCheckFlags
	open := func(_ context.Context, f *hyroxCheckFlags) (shared.Database, func(context.Context, *pbsvc.SubmitInputRequest) error, func(), error) {
		opened = f
		return checkDB(t, &writes), func(context.Context, *pbsvc.SubmitInputRequest) error { submits++; return nil }, func() {}, nil
	}
	if err := hyroxResultsCommand(context.Background(), []string{"check", "--dry-run"}, &out, &errOut, fixtureDeps(t, true, open)); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	if opened == nil || !opened.dryRun {
		t.Fatalf("opener flags %+v", opened)
	}
	if submits != 0 || writes != 0 {
		t.Errorf("dry run wrote: submits %d writes %d", submits, writes)
	}
	s := out.String()
	for _, want := range []string{"in-1", "would submit", "01:26:08", "Roxzone: 14:48", "checked 1, resolved 1, expired 0"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
}

func TestHyroxResultsCheck_Submits(t *testing.T) {
	var out, errOut bytes.Buffer
	writes := 0
	var got []*pbsvc.SubmitInputRequest
	open := func(_ context.Context, f *hyroxCheckFlags) (shared.Database, func(context.Context, *pbsvc.SubmitInputRequest) error, func(), error) {
		return checkDB(t, &writes), func(_ context.Context, r *pbsvc.SubmitInputRequest) error { got = append(got, r); return nil }, func() {}, nil
	}
	if err := hyroxResultsCommand(context.Background(), []string{"check"}, &out, &errOut, fixtureDeps(t, true, open)); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	if len(got) != 1 || got[0].PendingInputId != "in-1" || !strings.Contains(got[0].InputData["title"], "01:26:08") {
		t.Fatalf("submitted %v", got)
	}
	if !strings.Contains(out.String(), "checked 1, resolved 1, expired 0") {
		t.Errorf("output %q", out.String())
	}
}

func TestHyroxResultsLookup_NeedsName(t *testing.T) {
	for _, name := range []string{"", "King", "|James"} {
		var out, errOut bytes.Buffer
		deps := fixtureDeps(t, true, nil)
		args := []string{"lookup", "--date", "2026-12-03", "--venue", "London ExCEL", "--division", "H_", "--start", "09:30:24"}
		if name != "" {
			args = append(args, "--name", name)
		}
		err := hyroxResultsCommand(context.Background(), args, &out, &errOut, deps)
		if err == nil || !strings.Contains(err.Error(), "--name is required (Surname|Firstname)") {
			t.Errorf("--name %q: err %v", name, err)
		}
	}
}
