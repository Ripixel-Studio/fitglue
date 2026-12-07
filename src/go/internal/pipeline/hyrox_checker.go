package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/fitglue/server/src/go/internal/infra"
	tagger "github.com/fitglue/server/src/go/internal/pipeline/enricher/providers/hybrid_race_tagger"
	shared "github.com/fitglue/server/src/go/pkg"
	"github.com/fitglue/server/src/go/pkg/hyrox"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
	pbsvc "github.com/fitglue/server/src/go/pkg/types/pb/services/pipeline"
)

// officialStateKey marks an official-results input the checker has given up on
// (ProviderMetadata, "EXPIRED"); such an input stays WAITING and is skipped from then on.
const officialStateKey = "official_results_state"

// After slowAfter since an input was created it is looked up at most every slowEvery:
// a result not up in the first hours rarely lands in the next 15 minutes, and up to
// seven requests a pass for 48 h is more than the results site needs to see.
const (
	slowAfter = 6 * time.Hour
	slowEvery = time.Hour
)

// HyroxChecker upgrades calendar Hyrox races with their official result. The tagger
// leaves a WAITING, auto-populated "official_results" input when the result is not up
// yet; every pass looks each one up on results.hyrox.com and, once it is posted, submits
// tagger.OfficialInputData through SubmitInput, which resumes the pipeline (the
// destinations Update the activity in place). Past its AutoDeadline (48 h) an input is
// marked EXPIRED with no prompt, no new input and no push: Jarvis raises the one Health
// warning. A results-site error leaves the input WAITING for the next pass. An input
// older than slowAfter (6 h) is looked up at most hourly.
type HyroxChecker struct {
	db      shared.Database
	results *hyroxresults.Client
	cfg     func(userID, pipelineID string) (name, gender string)
	logger  infra.Logger

	submit     submitFunc
	now        func() time.Time
	firstDelay time.Duration

	// lastLookup is when each input ("user/input id") was last looked up, in this
	// process: a restart costs at most one early lookup per input.
	lookupMu   sync.Mutex
	lastLookup map[string]time.Time

	// DryRun, when set, is told what each input would get ("submit" with the InputData,
	// or "expire") and nothing is written.
	DryRun func(in *pbpipeline.PendingInput, action string, data map[string]string)
}

// NewHyroxChecker wires the checker. cfg gives the tagger's results-site name
// ("Surname|Firstname") and gender for an input's user and pipeline (HyroxResultsConfig).
// Resolved inputs go through svc.SubmitInput; WithSubmit replaces that (fitgluectl
// submits over gRPC).
func NewHyroxChecker(db shared.Database, svc *Service, results *hyroxresults.Client, cfg func(userID, pipelineID string) (name, gender string), logger infra.Logger) *HyroxChecker {
	c := &HyroxChecker{
		db:         db,
		results:    results,
		cfg:        cfg,
		logger:     logger,
		now:        time.Now,
		firstDelay: time.Minute,
		lastLookup: map[string]time.Time{},
	}
	c.submit = func(ctx context.Context, req *pbsvc.SubmitInputRequest) error {
		if svc == nil {
			return errors.New("hyrox checker: no pipeline service to submit through")
		}
		_, err := svc.SubmitInput(ctx, req)
		return err
	}
	return c
}

// WithSubmit replaces how a resolved input is submitted.
func (c *HyroxChecker) WithSubmit(submit func(ctx context.Context, req *pbsvc.SubmitInputRequest) error) *HyroxChecker {
	c.submit = submit
	return c
}

// HyroxResultsConfig reads the results-site name and gender from the hybrid race
// tagger's typed_config in the user's pipeline. Empty when the pipeline or the tagger is
// not there.
func HyroxResultsConfig(db shared.Database) func(userID, pipelineID string) (name, gender string) {
	return func(userID, pipelineID string) (string, string) {
		pipelines, err := db.GetUserPipelines(context.Background(), userID)
		if err != nil {
			return "", ""
		}
		for _, p := range pipelines {
			if p.Id != pipelineID {
				continue
			}
			for _, e := range p.Enrichers {
				if e.ProviderType == pbplugin.EnricherProviderType_ENRICHER_PROVIDER_HYBRID_RACE_TAGGER {
					return e.TypedConfig[tagger.ConfigResultsName], e.TypedConfig[tagger.ConfigResultsGender]
				}
			}
		}
		return "", ""
	}
}

// isOfficialInput: only the tagger's official-results inputs are the checker's; parkrun's
// and the tagger's race_selection inputs never are.
func isOfficialInput(in *pbpipeline.PendingInput) bool {
	return in.EnricherProviderId == tagger.ProviderID &&
		in.Status == pbpipeline.PendingInput_STATUS_WAITING &&
		in.ProviderMetadata[officialKindKey] == tagger.OfficialKind
}

const officialKindKey = "kind"

// Loop runs RunOnce a minute after start and then every interval until ctx ends.
func (c *HyroxChecker) Loop(ctx context.Context, every time.Duration) {
	wait := c.firstDelay
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		c.pass(ctx)
		wait = every
	}
}

// pass is one Loop pass. A panic in it (the lookup, the parsing, the submit) is logged
// and the loop goes on: the checker shares a process with the pipeline's ingest.
func (c *HyroxChecker) pass(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error(ctx, "hyrox checker: pass panicked", "panic", r)
		}
	}()
	checked, resolved, expired, err := c.RunOnce(ctx)
	if err != nil {
		c.logger.Warn(ctx, "hyrox checker: pass failed", "error", err)
	} else if checked > 0 {
		c.logger.Info(ctx, "hyrox checker: pass done", "checked", checked, "resolved", resolved, "expired", expired)
	}
}

// RunOnce looks every waiting official-results input up once. checked counts the inputs
// looked at (an expired or erroring one included); err is only a failure to list them.
func (c *HyroxChecker) RunOnce(ctx context.Context) (checked, resolved, expired int, err error) {
	inputs, err := c.db.ListPendingInputsByEnricher(ctx, tagger.ProviderID, pbpipeline.PendingInput_STATUS_WAITING)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, in := range inputs {
		if !isOfficialInput(in) || in.ProviderMetadata[officialStateKey] == "EXPIRED" || c.resting(in) {
			continue
		}
		checked++
		switch c.check(ctx, in) {
		case outcomeResolved:
			resolved++
		case outcomeExpired:
			expired++
		}
	}
	return checked, resolved, expired, nil
}

// resting: an input older than slowAfter that was looked up under slowEvery ago waits
// (never one past its deadline, which is expired at once).
func (c *HyroxChecker) resting(in *pbpipeline.PendingInput) bool {
	now := c.now()
	if in.AutoDeadline != nil && now.After(in.AutoDeadline.AsTime()) {
		return false
	}
	if in.CreatedAt == nil || now.Sub(in.CreatedAt.AsTime()) < slowAfter {
		return false
	}
	c.lookupMu.Lock()
	defer c.lookupMu.Unlock()
	last, ok := c.lastLookup[lookupKey(in)]
	return ok && now.Sub(last) < slowEvery
}

func lookupKey(in *pbpipeline.PendingInput) string { return in.UserId + "/" + in.ActivityId }

// check settles one input: outcomeResolved, outcomeExpired or outcomeSkipped (still
// waiting).
func (c *HyroxChecker) check(ctx context.Context, in *pbpipeline.PendingInput) string {
	log := []any{"input_id", in.ActivityId, "user_id", in.UserId, "race", in.ProviderMetadata["calendar_title"]}

	if in.AutoDeadline != nil && c.now().After(in.AutoDeadline.AsTime()) {
		if c.DryRun != nil {
			c.DryRun(in, "expire", nil)
			return outcomeExpired
		}
		if err := c.db.UpdatePendingInput(ctx, in.UserId, in.ActivityId, map[string]interface{}{
			// Nested map: a merge of this one leaf, keeping the rest of provider_metadata.
			"provider_metadata": map[string]interface{}{officialStateKey: "EXPIRED"},
			"updated_at":        c.now(),
		}); err != nil {
			c.logger.Warn(ctx, "hyrox checker: failed to mark the input expired; retrying next pass", append(log, "error", err)...)
			return outcomeSkipped
		}
		c.logger.Warn(ctx, "hyrox checker: no official result within the deadline; gave up", log...)
		return outcomeExpired
	}

	var name string
	if c.cfg != nil {
		name, _ = c.cfg(in.UserId, in.PipelineId)
	}
	surname, firstname, _ := strings.Cut(name, "|")
	surname, firstname = strings.TrimSpace(surname), strings.TrimSpace(firstname)
	if surname == "" || firstname == "" {
		c.logger.Warn(ctx, "hyrox checker: the tagger has no results_name (\"Surname|Firstname\"); skipping", log...)
		return outcomeSkipped
	}
	meta := in.ProviderMetadata
	raceStart, err1 := time.Parse(time.RFC3339, meta["calendar_start"])
	activityStart, err2 := time.Parse(time.RFC3339, meta["activity_start"])
	div, ok := hyrox.DivisionByKey(meta["division_key"])
	if err1 != nil || err2 != nil || !ok || meta["venue"] == "" || meta["division_prefix"] == "" {
		c.logger.Warn(ctx, "hyrox checker: input metadata incomplete; skipping", log...)
		return outcomeSkipped
	}

	c.lookupMu.Lock()
	if c.lastLookup == nil {
		c.lastLookup = map[string]time.Time{}
	}
	c.lastLookup[lookupKey(in)] = c.now()
	c.lookupMu.Unlock()
	result, err := c.results.Find(ctx, hyroxresults.Query{
		Date:           raceStart.In(londonLoc),
		Venue:          meta["venue"],
		DivisionPrefix: meta["division_prefix"],
		Surname:        surname,
		Firstname:      firstname,
		ActivityStart:  activityStart,
	})
	if errors.Is(err, hyroxresults.ErrNotPosted) {
		return outcomeSkipped
	}
	if err != nil {
		c.logger.Warn(ctx, "hyrox checker: results lookup failed; still waiting", append(log, "error", err)...)
		return outcomeSkipped
	}

	data := tagger.OfficialInputData(result, div)
	if c.DryRun != nil {
		c.DryRun(in, "submit", data)
		return outcomeResolved
	}
	if err := c.submit(ctx, &pbsvc.SubmitInputRequest{
		UserId:         in.UserId,
		PendingInputId: in.ActivityId,
		InputData:      data,
	}); err != nil {
		c.logger.Warn(ctx, "hyrox checker: submit failed; retrying next pass", append(log, "error", err)...)
		return outcomeSkipped
	}
	c.logger.Info(ctx, "hyrox checker: official result submitted", append(log, "title", data["title"])...)
	return outcomeResolved
}

var londonLoc = func() *time.Location {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return time.UTC
	}
	return loc
}()
