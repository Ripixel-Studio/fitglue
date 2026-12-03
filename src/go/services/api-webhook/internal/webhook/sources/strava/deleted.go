package strava

import (
	"context"
	"log/slog"
	"strings"
	"time"

	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
)

// closeDeletedActivity handles a Strava "delete" event: any input FitGlue is still
// waiting on for that activity is closed, and a run still paused on it is cancelled.
//
// Why (SERVER-11, 3 Dec 2026): a Hyrox reached Strava twice; the duplicate was deleted
// while its run sat paused for input. The inputs stayed on the phone, were later closed
// with "continue without", and the resumed run made a second showcase, a second Hevy
// workout, and a 404 on the Strava update. A cancelled run is skipped on any later
// resume (the orchestrator's cancelled-run guard), as CancelPipelineRun does.
//
// A run that already reached its destinations (SYNCED, SYNCED_WITH_PENDING …) is left
// alone: removing what it published is not something a webhook should do silently.
// Best effort: failures are logged at warn and the webhook is still acknowledged.
func (p *Provider) closeDeletedActivity(ctx context.Context, userID, stravaID string) {
	if p.db == nil {
		return
	}
	inputs, err := p.db.ListPendingInputs(ctx, userID)
	if err != nil {
		slog.Warn("strava delete: listing pending inputs failed", "activity_id", stravaID, "error", err)
		return
	}
	prefix := pbactivity.ActivitySource_SOURCE_STRAVA.String() + ":" + stravaID + ":"
	now := time.Now()
	closed := 0
	runs := map[string]bool{}
	for _, in := range inputs {
		if !strings.HasPrefix(in.GetActivityId(), prefix) || in.GetStatus() != pbpipeline.PendingInput_STATUS_WAITING {
			continue
		}
		if err := p.db.UpdatePendingInput(ctx, userID, in.GetActivityId(), map[string]interface{}{
			"status":       int32(pbpipeline.PendingInput_STATUS_COMPLETED),
			"completed_at": now,
			"updated_at":   now,
		}); err != nil {
			slog.Warn("strava delete: closing pending input failed", "pending_input_id", in.GetActivityId(), "error", err)
			continue
		}
		closed++
		if linked := in.GetLinkedActivityId(); linked != "" {
			runs[linked] = true
		}
	}
	cancelled := 0
	for linked := range runs {
		run, err := p.db.GetPipelineRunByActivityId(ctx, userID, linked)
		if err != nil || run == nil {
			continue
		}
		if run.Status != pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_PENDING &&
			run.Status != pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_RUNNING {
			continue
		}
		if err := p.db.UpdatePipelineRun(ctx, userID, run.Id, map[string]interface{}{
			"status":         int32(pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_CANCELLED),
			"status_message": "Source activity was deleted on Strava",
			"updated_at":     now,
		}); err != nil {
			slog.Warn("strava delete: cancelling paused run failed", "run_id", run.Id, "error", err)
			continue
		}
		cancelled++
	}
	slog.Info("strava delete: closed what FitGlue held open for the activity",
		"activity_id", stravaID, "pending_inputs_closed", closed, "runs_cancelled", cancelled)
}
