package activity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers/personal_records"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbevents "github.com/fitglue/server/src/go/pkg/types/pb/models/events"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
)

var personalRecordsApplied = pbplugin.EnricherProviderType_ENRICHER_PROVIDER_PERSONAL_RECORDS.String()

// RecordsActivity is one showcased activity as fitgluectl rebuild-strength-records
// patches it: every copy FitGlue keeps of its records.
type RecordsActivity struct {
	UserID string
	Doc    *pbactivity.ShowcasedActivity
	Entry  *pbactivity.ShowcaseProfileEntry

	blob    *pbevents.EnrichedActivityEvent
	blobURI string

	docChanged, blobChanged, entryChanged bool
}

// Data is the activity data, nil when none is stored.
func (a *RecordsActivity) Data() *pbactivity.StandardizedActivity {
	if a.Doc.ActivityData != nil {
		return a.Doc.ActivityData
	}
	return a.blob.GetActivityData()
}

// Start is when the activity started.
func (a *RecordsActivity) Start() time.Time { return a.Doc.GetStartTime().AsTime() }

// Records are its stored records.
func (a *RecordsActivity) Records() []*pbactivity.PersonalRecord {
	if e := a.Doc.GetEnrichments(); e != nil {
		return e.GetPersonalRecords().GetRecords()
	}
	return a.blob.GetEnrichments().GetPersonalRecords().GetRecords()
}

// Changed reports whether any stored copy differs from what was loaded.
func (a *RecordsActivity) Changed() bool { return a.docChanged || a.blobChanged || a.entryChanged }

// LoadRecordsActivity reads the showcase and its data blob. Nothing is written.
func (s *Service) LoadRecordsActivity(ctx context.Context, entry *pbactivity.ShowcaseProfileEntry) (*RecordsActivity, error) {
	doc, owner, err := s.store.GetPublicShowcase(ctx, entry.ShowcaseId)
	if err != nil {
		return nil, fmt.Errorf("showcase %s: %w", entry.ShowcaseId, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("showcase %s not found", entry.ShowcaseId)
	}
	a := &RecordsActivity{UserID: owner, Doc: doc, Entry: entry}
	if doc.ActivityDataUri == "" {
		return a, nil
	}
	raw, err := s.blobStore.Get(ctx, "", doc.ActivityDataUri)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", doc.ActivityDataUri, err)
	}
	var ev pbevents.EnrichedActivityEvent
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("decode %s: %w", doc.ActivityDataUri, err)
	}
	a.blob, a.blobURI = &ev, doc.ActivityDataUri
	return a, nil
}

// SetStrengthRecords replaces the activity's lift records with results, in
// memory: its enrichment and metadata, the records block of every stored
// description, and the entry's PR label. Its other records and words stay.
func (a *RecordsActivity) SetStrengthRecords(results []personal_records.NewPRResult) {
	doc0, blob0, entry0 := proto.Clone(a.Doc), proto.Clone(a.blob), proto.Clone(a.Entry)

	var cardio, lifts, hybrid []*pbactivity.PersonalRecord // the enricher's order
	for _, r := range a.Records() {
		switch {
		case personal_records.IsStrengthRecord(r.RecordType):
		case strings.HasPrefix(r.RecordType, "hybrid_race_"):
			hybrid = append(hybrid, r)
		default:
			cardio = append(cardio, r)
		}
	}
	messages := make([]string, 0, len(results))
	for _, r := range results {
		lifts = append(lifts, r.ToRecord())
		messages = append(messages, r.DisplayMessage)
	}
	records := slices.Concat(cardio, lifts, hybrid)
	hadRecords := len(a.Records()) > 0

	if hadRecords || len(records) > 0 {
		set := func(e *pbactivity.ActivityEnrichments) {
			e.PersonalRecords = nil
			if len(records) > 0 {
				e.PersonalRecords = &pbactivity.PersonalRecordsSummary{Records: records}
			}
		}
		switch { // where this showcase keeps its enrichments
		case a.Doc.Enrichments != nil:
			set(a.Doc.Enrichments)
			if a.blob.GetEnrichments() != nil {
				set(a.blob.Enrichments)
			}
		case a.blob != nil:
			if a.blob.Enrichments == nil {
				a.blob.Enrichments = &pbactivity.ActivityEnrichments{}
			}
			set(a.blob.Enrichments)
		default:
			a.Doc.Enrichments = &pbactivity.ActivityEnrichments{}
			set(a.Doc.Enrichments)
		}
		if len(records) > 0 && !slices.Contains(a.Doc.AppliedEnrichments, personalRecordsApplied) {
			a.Doc.AppliedEnrichments = append(a.Doc.AppliedEnrichments, personalRecordsApplied)
		}
		if a.blob != nil {
			if len(records) > 0 && !slices.Contains(a.blob.AppliedEnrichments, personalRecordsApplied) {
				a.blob.AppliedEnrichments = append(a.blob.AppliedEnrichments, personalRecordsApplied)
			}
			if a.blob.EnrichmentMetadata == nil {
				a.blob.EnrichmentMetadata = map[string]string{}
			}
			for k := range a.blob.EnrichmentMetadata {
				if strings.HasPrefix(k, "pr_") {
					delete(a.blob.EnrichmentMetadata, k)
				}
			}
			for k, v := range personal_records.RecordMetadata(records) {
				a.blob.EnrichmentMetadata[k] = v
			}
		}
		a.Entry.PrLabel = nil
		if len(records) > 0 {
			label := formatPRLabel(records[0])
			a.Entry.PrLabel = &label
		}
	}

	a.Doc.Description = personal_records.RewriteStrengthLines(a.Doc.Description, messages)
	if d := a.Doc.ActivityData; d != nil {
		d.Description = personal_records.RewriteStrengthLines(d.Description, messages)
	}
	if a.blob != nil {
		a.blob.Description = personal_records.RewriteStrengthLines(a.blob.Description, messages)
		if d := a.blob.ActivityData; d != nil {
			d.Description = personal_records.RewriteStrengthLines(d.Description, messages)
		}
	}
	a.docChanged = !proto.Equal(doc0, a.Doc)
	a.blobChanged = !proto.Equal(blob0, a.blob)
	a.entryChanged = !proto.Equal(entry0, a.Entry)
}

// SaveRecordsActivity writes the copies SetStrengthRecords changed and tells the
// site exporter.
func (s *Service) SaveRecordsActivity(ctx context.Context, a *RecordsActivity) error {
	if a.blobChanged {
		raw, err := protojson.Marshal(a.blob)
		if err != nil {
			return fmt.Errorf("encode blob: %w", err)
		}
		if err := s.blobStore.Write(ctx, "", a.blobURI, raw); err != nil {
			return fmt.Errorf("write %s: %w", a.blobURI, err)
		}
	}
	if a.docChanged {
		if _, err := s.store.UpdateShowcase(ctx, a.UserID, a.Doc); err != nil {
			return fmt.Errorf("update showcase %s: %w", a.Doc.ShowcaseId, err)
		}
	}
	if a.entryChanged {
		if err := s.store.SetShowcaseProfileEntry(ctx, a.UserID, a.Entry); err != nil {
			return fmt.Errorf("update entry %s: %w", a.Doc.ShowcaseId, err)
		}
	}
	if a.Changed() {
		s.siteActivityChanged(ctx, a.Doc.ShowcaseId)
	}
	return nil
}

// RecordEvent is one lift record set at a time.
type RecordEvent struct {
	At     time.Time
	Result personal_records.NewPRResult
}

// SetRoundupStrengthRecords replaces a stored roundup's lift records with the
// ones events (oldest first) set in its period, the last per record type, and
// rebuilds its records callout, in memory. It reports whether anything changed.
// The story is not rewritten: it quotes the counts, so regenerate it after.
func (s *Service) SetRoundupStrengthRecords(ctx context.Context, userID string, r *pbactivity.ShowcaseRoundup, events []RecordEvent) (bool, error) {
	before := proto.Clone(r)
	start, end := r.GetPeriodStart().AsTime(), r.GetPeriodEnd().AsTime()
	last := map[string]*pbactivity.ShowcaseTopPR{}
	for _, e := range events {
		if e.At.Before(start) || !e.At.Before(end) {
			continue
		}
		last[e.Result.RecordType] = &pbactivity.ShowcaseTopPR{
			RecordType: e.Result.RecordType, Value: e.Result.NewValue, Unit: e.Result.Unit,
			PreviousValue: e.Result.PreviousValue, AchievedAt: timestamppb.New(e.At),
		}
	}
	var prs []*pbactivity.ShowcaseTopPR
	for _, pr := range r.PrsAchieved {
		if !personal_records.IsStrengthRecord(pr.RecordType) {
			prs = append(prs, pr)
		}
	}
	for _, pr := range last {
		prs = append(prs, pr)
	}
	sort.SliceStable(prs, func(i, j int) bool { return prs[i].RecordType < prs[j].RecordType })
	if len(prs) == len(r.PrsAchieved) && slices.EqualFunc(prs, r.PrsAchieved, func(a, b *pbactivity.ShowcaseTopPR) bool { return proto.Equal(a, b) }) {
		return false, nil
	}
	r.PrsAchieved = prs

	entries, err := s.store.ListShowcaseEntriesInRange(ctx, userID, start, end)
	if err != nil {
		return false, fmt.Errorf("entries of %s: %w", r.PeriodKey, err)
	}
	var callouts []*pbactivity.ShowcaseCalloutActivity
	for _, c := range r.CalloutActivities {
		if c.Kind != "PERSONAL RECORDS" {
			callouts = append(callouts, c)
		}
	}
	if c := recordsCallout(prs, entries); c != nil {
		callouts = append(callouts, c)
	}
	r.CalloutActivities = callouts
	return !proto.Equal(before, r), nil
}

// SaveRoundupRecords saves a roundup SetRoundupStrengthRecords changed and tells
// the site exporter.
func (s *Service) SaveRoundupRecords(ctx context.Context, r *pbactivity.ShowcaseRoundup) error {
	if err := s.store.SetRoundup(ctx, r); err != nil {
		return fmt.Errorf("save roundup %s: %w", r.PeriodKey, err)
	}
	s.siteRoundupChanged(ctx, r.Slug, r.PeriodKey)
	return nil
}
