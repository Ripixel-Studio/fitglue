package activity

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers/personal_records"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbevents "github.com/fitglue/server/src/go/pkg/types/pb/models/events"
)

func TestSetStrengthRecords_PatchesEveryCopyAndKeepsTheRest(t *testing.T) {
	const desc = "My words\n\n🏆 Personal Records:\n• 🏆 Deadlift 1RM: 120kg (previous: 90kg, +33.3%)\n\nAI Summary:\nText."
	ctx := context.Background()
	w := newLeedsWorld(t)
	w.doc.Description = desc
	d := leedsData()
	d.Description = desc
	raw, err := protojson.Marshal(&pbevents.EnrichedActivityEvent{
		ActivityData: d, Description: desc,
		EnrichmentMetadata: map[string]string{"pr_count": "2", "pr_1_type": "deadlift_1rm", "city": "Leeds"},
		Enrichments: &pbactivity.ActivityEnrichments{PersonalRecords: &pbactivity.PersonalRecordsSummary{Records: []*pbactivity.PersonalRecord{
			{RecordType: "deadlift_1rm", NewValue: 120, Unit: "kg"}, {RecordType: "longest_run", NewValue: 42726, Unit: "meters"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.written[leedsURI] = raw
	s := &Service{store: w.store, blobStore: w.blob}

	a, err := s.LoadRecordsActivity(ctx, w.entry)
	if err != nil {
		t.Fatal(err)
	}
	a.SetStrengthRecords([]personal_records.NewPRResult{{RecordType: "deadlift_1rm", NewValue: 120, Unit: "kg", DisplayMessage: "🏆 Deadlift 1RM: 120kg"}})
	if err := s.SaveRecordsActivity(ctx, a); err != nil {
		t.Fatal(err)
	}

	var got pbevents.EnrichedActivityEvent
	if err := protojson.Unmarshal(w.written[leedsURI], &got); err != nil {
		t.Fatal(err)
	}
	recs := got.Enrichments.PersonalRecords.Records
	if len(recs) != 2 || recs[0].RecordType != "longest_run" || recs[1].PreviousValue != nil {
		t.Fatalf("records = %v", recs)
	}
	if got.EnrichmentMetadata["city"] != "Leeds" || got.EnrichmentMetadata["pr_1_value"] != "120kg" {
		t.Fatalf("metadata = %v", got.EnrichmentMetadata)
	}
	want := strings.Replace(desc, " (previous: 90kg, +33.3%)", "", 1)
	for name, v := range map[string]string{"doc": w.setDoc.Description, "blob": got.Description, "data": got.ActivityData.Description} {
		if v != want {
			t.Errorf("%s description = %q", name, v)
		}
	}
	if len(got.ActivityData.Sessions[0].StrengthSets) != 1 || w.setEnt.PrLabel == nil {
		t.Fatal("sets lost or label missing")
	}

	again, _ := s.LoadRecordsActivity(ctx, w.entry)
	again.SetStrengthRecords([]personal_records.NewPRResult{{RecordType: "deadlift_1rm", NewValue: 120, Unit: "kg", DisplayMessage: "🏆 Deadlift 1RM: 120kg"}})
	if again.Changed() {
		t.Fatal("a second run should change nothing")
	}
}

func TestSetRoundupStrengthRecords_KeepsBeatenOnesInTheirPeriod(t *testing.T) {
	w := newLeedsWorld(t)
	s := &Service{store: w.store}
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 9, 0, 0, 0, time.UTC) }
	event := func(at time.Time, v float64) RecordEvent {
		return RecordEvent{At: at, Result: personal_records.NewPRResult{RecordType: "squat_1rm", NewValue: v, Unit: "kg"}}
	}
	r := &pbactivity.ShowcaseRoundup{
		PeriodKey: "month-01-2026", PeriodStart: timestamppb.New(day(1, 1).Add(-9 * time.Hour)), PeriodEnd: timestamppb.New(day(2, 1).Add(-9 * time.Hour)),
		PrsAchieved:       []*pbactivity.ShowcaseTopPR{{RecordType: "fastest_5k", Value: 1300, Unit: "seconds"}, {RecordType: "shrug_1rm", Value: 60, Unit: "kg"}},
		CalloutActivities: []*pbactivity.ShowcaseCalloutActivity{{Kind: "BIGGEST SESSION"}, {Kind: "PERSONAL RECORDS", StatValue: "9"}},
	}
	events := []RecordEvent{event(day(1, 5), 50), event(day(1, 20), 60), event(day(2, 5), 70)}
	changed, err := s.SetRoundupStrengthRecords(context.Background(), "u1", r, events)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	if len(r.PrsAchieved) != 2 || r.PrsAchieved[0].RecordType != "fastest_5k" || r.PrsAchieved[1].Value != 60 {
		t.Fatalf("prs = %v", r.PrsAchieved)
	}
	if n := len(r.CalloutActivities); n != 2 || r.CalloutActivities[1].StatValue != "2" {
		t.Fatalf("callouts = %v", r.CalloutActivities)
	}
	if changed, _ := s.SetRoundupStrengthRecords(context.Background(), "u1", r, events); changed {
		t.Fatal("a second run should change nothing")
	}
}
