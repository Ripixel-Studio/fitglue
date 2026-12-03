package strava

import (
	"context"
	"testing"

	"github.com/fitglue/server/src/go/pkg/testing/mocks"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	"github.com/fitglue/server/src/go/services/api-webhook/internal/webhook"
)

// SERVER-11 (3 Dec 2026): a duplicate deleted on Strava while paused for input. Its
// waiting inputs are closed and its paused run cancelled, so nothing resumes it later.
// Inputs for other activities, and runs that already reached destinations, are untouched.
func TestFetchActivity_DeleteClosesPausedRun(t *testing.T) {
	inputs := []*pbpipeline.PendingInput{
		{ActivityId: "SOURCE_STRAVA:21212850461:user_input", Status: pbpipeline.PendingInput_STATUS_WAITING, LinkedActivityId: "dup"},
		{ActivityId: "SOURCE_STRAVA:21212850461:photo-upload", Status: pbpipeline.PendingInput_STATUS_WAITING, LinkedActivityId: "dup"},
		{ActivityId: "SOURCE_STRAVA:21212850461:hdrop", Status: pbpipeline.PendingInput_STATUS_COMPLETED, LinkedActivityId: "dup"},
		{ActivityId: "SOURCE_STRAVA:21212835730:user_input", Status: pbpipeline.PendingInput_STATUS_WAITING, LinkedActivityId: "kept"},
		{ActivityId: "SOURCE_STRAVA:212128504610:user_input", Status: pbpipeline.PendingInput_STATUS_WAITING, LinkedActivityId: "other"},
	}
	runs := map[string]*pbpipeline.PipelineRun{
		"dup":   {Id: "run-dup", Status: pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_PENDING},
		"kept":  {Id: "run-kept", Status: pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_PENDING},
		"other": {Id: "run-other", Status: pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_PENDING},
	}
	closed := map[string]int32{}
	cancelled := map[string]int32{}
	db := &mocks.MockDatabase{
		ListPendingInputsFunc: func(context.Context, string) ([]*pbpipeline.PendingInput, error) { return inputs, nil },
		UpdatePendingInputFunc: func(_ context.Context, _ string, id string, data map[string]interface{}) error {
			closed[id] = data["status"].(int32)
			return nil
		},
		GetPipelineRunByActivityIdFunc: func(_ context.Context, _ string, id string) (*pbpipeline.PipelineRun, error) {
			return runs[id], nil
		},
		UpdatePipelineRunFunc: func(_ context.Context, _ string, id string, data map[string]interface{}) error {
			cancelled[id] = data["status"].(int32)
			return nil
		},
	}
	p := NewProvider("secret", db)

	payload, err := p.FetchActivity(context.Background(), nil, "user-1", &webhook.WebhookEvent{
		Provider: "strava", ActivityID: "21212850461", Event: "delete",
	})
	if err != nil || payload != nil {
		t.Fatalf("delete must not produce a payload: %v, %v", payload, err)
	}

	completed := int32(pbpipeline.PendingInput_STATUS_COMPLETED)
	if len(closed) != 2 || closed["SOURCE_STRAVA:21212850461:user_input"] != completed || closed["SOURCE_STRAVA:21212850461:photo-upload"] != completed {
		t.Errorf("closed inputs = %v, want the two waiting inputs of 21212850461", closed)
	}
	if len(cancelled) != 1 || cancelled["run-dup"] != int32(pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_CANCELLED) {
		t.Errorf("cancelled runs = %v, want only run-dup", cancelled)
	}
}

// A run that already reached its destinations is not cancelled by a delete.
func TestFetchActivity_DeleteLeavesSyncedRun(t *testing.T) {
	db := &mocks.MockDatabase{
		ListPendingInputsFunc: func(context.Context, string) ([]*pbpipeline.PendingInput, error) {
			return []*pbpipeline.PendingInput{{ActivityId: "SOURCE_STRAVA:1:photo-upload", Status: pbpipeline.PendingInput_STATUS_WAITING, LinkedActivityId: "a"}}, nil
		},
		GetPipelineRunByActivityIdFunc: func(context.Context, string, string) (*pbpipeline.PipelineRun, error) {
			return &pbpipeline.PipelineRun{Id: "run-a", Status: pbpipeline.PipelineRunStatus_PIPELINE_RUN_STATUS_SYNCED_WITH_PENDING}, nil
		},
		UpdatePipelineRunFunc: func(context.Context, string, string, map[string]interface{}) error {
			t.Error("a synced run must not be cancelled")
			return nil
		},
	}
	if _, err := NewProvider("secret", db).FetchActivity(context.Background(), nil, "u", &webhook.WebhookEvent{ActivityID: "1", Event: "delete"}); err != nil {
		t.Fatal(err)
	}
}
