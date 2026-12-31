package personal_records

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	shared "github.com/fitglue/server/src/go/pkg"
	"github.com/fitglue/server/src/go/pkg/bootstrap"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbuser "github.com/fitglue/server/src/go/pkg/types/pb/models/user"
)

// StrengthRecordsFrom is when his strength records start (James, 2026-12-31): the
// machines he trained on before 2026 were mislabelled, so those weights are kept
// on their activities but never set, or stand as, a record. Cardio and Hyrox
// records are not affected.
var StrengthRecordsFrom = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// SectionHeader opens the records block of a description.
const SectionHeader = "🏆 Personal Records:"

var strengthSuffixes = []StrengthRecordSuffix{Suffix1RM, SuffixSetVolume, SuffixVolume, SuffixReps, SuffixHeaviestWeight}

// IsStrengthRecord reports whether a record type is a lift's (bench_press_1rm).
func IsStrengthRecord(recordType string) bool {
	if strings.HasPrefix(recordType, "hybrid_race_") {
		return false
	}
	for _, s := range strengthSuffixes {
		if strings.HasSuffix(recordType, string(s)) {
			return true
		}
	}
	return false
}

func activityStart(a *pbactivity.StandardizedActivity) time.Time {
	if len(a.GetSessions()) > 0 && a.Sessions[0].StartTime != nil {
		return a.Sessions[0].StartTime.AsTime()
	}
	if a.GetStartTime() != nil {
		return a.StartTime.AsTime()
	}
	return time.Time{}
}

// memoryRecords is the record store of a replay. Only the two calls the strength
// check makes are implemented.
type memoryRecords struct {
	shared.Database
	records map[string]*pbuser.PersonalRecord
}

func (m *memoryRecords) GetPersonalRecord(_ context.Context, _, recordType string) (*pbuser.PersonalRecord, error) {
	if r, ok := m.records[recordType]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("record %s not found", recordType)
}

func (m *memoryRecords) SetPersonalRecord(_ context.Context, _ string, r *pbuser.PersonalRecord) error {
	m.records[r.RecordType] = r
	return nil
}

// ReplayStrength runs the live strength check over the activities, oldest first,
// from an empty store. The results are per activity, index for index (nil: none),
// with the records standing at the end. Nothing is written.
//
// Any activity with lifted sets counts, whatever its type: the live check sees the
// source's type (a Hevy workout), and the type mapper turns some of those into a
// ride or HIIT afterwards.
func ReplayStrength(ctx context.Context, activities []*pbactivity.StandardizedActivity) ([][]NewPRResult, map[string]*pbuser.PersonalRecord, error) {
	mem := &memoryRecords{records: map[string]*pbuser.PersonalRecord{}}
	p := &PersonalRecordsProvider{Service: &bootstrap.Service{DB: mem}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	order := make([]int, len(activities))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return activityStart(activities[order[a]]).Before(activityStart(activities[order[b]]))
	})
	out := make([][]NewPRResult, len(activities))
	for _, i := range order {
		prs, err := p.checkStrengthRecords(ctx, logger, activities[i], "replay")
		if err != nil {
			return nil, nil, err
		}
		out[i] = prs
	}
	return out, mem.records, nil
}

// ToRecord is a result as the activity's enrichment stores it.
func (r NewPRResult) ToRecord() *pbactivity.PersonalRecord {
	return &pbactivity.PersonalRecord{
		RecordType: r.RecordType, NewValue: r.NewValue, Unit: r.Unit, DisplayMessage: r.DisplayMessage,
		PreviousValue: r.PreviousValue, Improvement: r.Improvement,
	}
}

// RecordMetadata is the pr_* metadata for an activity's records.
func RecordMetadata(records []*pbactivity.PersonalRecord) map[string]string {
	if len(records) == 0 {
		return map[string]string{"pr_status": "no_new_prs"}
	}
	m := map[string]string{"pr_status": "pr_detected", "pr_count": fmt.Sprint(len(records))}
	for i, r := range records {
		prefix := fmt.Sprintf("pr_%d_", i)
		m[prefix+"type"] = r.RecordType
		m[prefix+"label"] = formatRecordTypeForDisplay(r.RecordType)
		m[prefix+"value"] = formatPRValue(r.NewValue, r.Unit)
	}
	return m
}

// strengthLine reports whether a line of the records block is a lift's.
func strengthLine(line string) bool {
	label, _, ok := strings.Cut(line, ": ")
	if !ok {
		return false
	}
	for _, s := range []string{" 1RM", " Best Set Volume", " Total Volume", " Max Reps", " Heaviest Weight"} {
		if strings.HasSuffix(label, s) {
			return true
		}
	}
	return false
}

// RewriteStrengthLines replaces the lift lines of a description's records block
// with the given messages. Every other line of the block, and every other word
// of the description, stays. A block left empty is removed. One is added only
// to a description FitGlue wrote sections into (before its AI summary, else its
// streak): text that is all his own is returned as it is.
func RewriteStrengthLines(desc string, messages []string) string {
	eol := "\n"
	if strings.Contains(desc, "\r\n") {
		eol = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(desc, "\r\n", "\n"), "\n")
	at := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == SectionHeader {
			at = i
			break
		}
	}
	var before, kept, after []string
	if at >= 0 {
		end := at + 1
		for end < len(lines) && strings.HasPrefix(lines[end], "• ") {
			if !strengthLine(lines[end]) {
				kept = append(kept, lines[end])
			}
			end++
		}
		before, after = lines[:at], lines[end:]
	} else {
		if len(messages) == 0 {
			return desc
		}
		at = insertAt(lines)
		if at < 0 {
			return desc
		}
		before, after = lines[:at], lines[at:]
	}
	for _, m := range messages {
		kept = append(kept, "• "+m)
	}
	before, after = trimBlank(before, false), trimBlank(after, true)
	var out []string
	add := func(block []string) {
		if len(block) == 0 {
			return
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, block...)
	}
	add(before)
	if len(kept) > 0 {
		add(append([]string{SectionHeader}, kept...))
	}
	add(after)
	return strings.Join(out, eol)
}

func insertAt(lines []string) int {
	for _, header := range []string{"AI Summary:", "🔥 Streak Tracker:"} {
		for i, l := range lines {
			l = strings.TrimSpace(l)
			if (i == 0 || strings.TrimSpace(lines[i-1]) == "") && (l == header || l == "✨ "+header) {
				return i
			}
		}
	}
	return -1
}

func trimBlank(lines []string, front bool) []string {
	for len(lines) > 0 {
		i := len(lines) - 1
		if front {
			i = 0
		}
		if strings.TrimSpace(lines[i]) != "" {
			break
		}
		if front {
			lines = lines[1:]
		} else {
			lines = lines[:i]
		}
	}
	return lines
}
