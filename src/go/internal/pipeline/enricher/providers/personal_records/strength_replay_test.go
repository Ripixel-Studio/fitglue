package personal_records

import (
	"context"
	"testing"
	"time"

	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func lift(id string, at time.Time, name string, kg float64, reps int32) *pbactivity.StandardizedActivity {
	return &pbactivity.StandardizedActivity{
		ExternalId: id, Type: pbactivity.ActivityType_ACTIVITY_TYPE_WEIGHT_TRAINING,
		Sessions: []*pbactivity.Session{{StartTime: timestamppb.New(at), StrengthSets: []*pbactivity.StrengthSet{{ExerciseName: name, WeightKg: kg, Reps: reps}}}},
	}
}

func TestReplayStrength_StartsAt2026(t *testing.T) {
	jan := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	acts := []*pbactivity.StandardizedActivity{ // out of order on purpose
		lift("feb", jan.AddDate(0, 1, 0), "Bench Press (Barbell)", 60, 5),
		lift("old", time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC), "Bench Press (Barbell)", 200, 10),
		lift("jan", jan, "Bench Press (Barbell)", 50, 5),
		lift("mar", jan.AddDate(0, 2, 0), "Bench Press (Barbell)", 55, 5),
	}
	acts[0].Type = pbactivity.ActivityType_ACTIVITY_TYPE_HIGH_INTENSITY_INTERVAL_TRAINING // retyped after the live check
	got, final, err := ReplayStrength(context.Background(), acts)
	if err != nil {
		t.Fatal(err)
	}
	if got[1] != nil || got[3] != nil {
		t.Fatalf("2025 or a lighter lift set a record: %v %v", got[1], got[3])
	}
	if len(got[2]) != 5 || got[2][0].PreviousValue != nil {
		t.Fatalf("January should be the first time: %+v", got[2])
	}
	if len(got[0]) != 4 || *got[0][0].PreviousValue >= got[0][0].NewValue { // reps unchanged
		t.Fatalf("February should beat January: %+v", got[0])
	}
	r := final["bench_press_heaviest_weight"]
	if r == nil || r.Value != 60 || *r.PreviousValue != 50 || r.ActivityId != "feb" {
		t.Fatalf("standing record = %+v", r)
	}
}

func TestIsStrengthRecord(t *testing.T) {
	for k, want := range map[string]bool{
		"deadlift_1rm": true, "deadlift_heaviest_weight": true, "wall_balls_reps": true,
		"fastest_5k": false, "longest_run": false, "highest_elevation_gain": false, "hybrid_race_hyrox_men_open_total_time": false,
	} {
		if IsStrengthRecord(k) != want {
			t.Errorf("%s: want %v", k, want)
		}
	}
}

func TestRewriteStrengthLines(t *testing.T) {
	const old = "• 🏆 Deadlift 1RM: 120kg (previous: 90kg, +33.3%)"
	for name, c := range map[string]struct {
		in   string
		msgs []string
		want string
	}{
		"replace, plain AI block kept": {"Mine.\n\nAlso mine.\n\n🏆 Personal Records:\n" + old + "\n\nAI Summary:\nText.", []string{"🏆 Deadlift 1RM: 120kg"},
			"Mine.\n\nAlso mine.\n\n🏆 Personal Records:\n• 🏆 Deadlift 1RM: 120kg\n\nAI Summary:\nText."},
		"empty block removed": {"🏆 Personal Records:\n" + old + "\n\n✨ AI Summary:\nText.", nil, "✨ AI Summary:\nText."},
		"cardio line kept":    {"🏆 Personal Records:\n• 🎉 Fastest 5K: 22:53\n" + old + "\n\nMine", nil, "🏆 Personal Records:\n• 🎉 Fastest 5K: 22:53\n\nMine"},
		"crlf":                {"Mine\r\n\r\n🏆 Personal Records:\r\n" + old + "\r\n\r\n✨ AI Summary:\r\nText.", nil, "Mine\r\n\r\n✨ AI Summary:\r\nText."},
		"added before the AI": {"Mine\n\n✨ AI Summary:\nText.", []string{"🏆 X 1RM: 1kg"}, "Mine\n\n🏆 Personal Records:\n• 🏆 X 1RM: 1kg\n\n✨ AI Summary:\nText."},
		"his words only":      {"All mine: PBs galore", []string{"🏆 X 1RM: 1kg"}, "All mine: PBs galore"},
	} {
		if got := RewriteStrengthLines(c.in, c.msgs); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
		if again := RewriteStrengthLines(c.want, c.msgs); again != c.want {
			t.Errorf("%s: not idempotent: %q", name, again)
		}
	}
}
