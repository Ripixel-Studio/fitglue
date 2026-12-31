// nolint:proto-json -- encoding/json here is for the local state files and Strava's REST JSON, plain structs

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fitglue/server/src/go/internal/activity"
	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers/personal_records"
	"github.com/fitglue/server/src/go/internal/user"
	firestore "github.com/fitglue/server/src/go/pkg/docstore"
	hevymap "github.com/fitglue/server/src/go/pkg/domain/sourcemap/hevy"
	stravamap "github.com/fitglue/server/src/go/pkg/domain/sourcemap/strava"
	infradb "github.com/fitglue/server/src/go/pkg/infrastructure/database"
	"github.com/fitglue/server/src/go/pkg/infrastructure/oauth"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbuser "github.com/fitglue/server/src/go/pkg/types/pb/models/user"
)

// `fitgluectl rebuild-strength-records` wipes his lift records and sets them again
// by running the live check over every showcased session, oldest first, from
// personal_records.StrengthRecordsFrom. Cardio and Hyrox records are kept. It
// rewrites every copy: users/{uid}/personal_records, each activity's enrichment,
// records block and PR label, and each stored roundup's records and callout.
// Exercises, sets, titles and his own words are never touched.
//
//	fitgluectl rebuild-strength-records              # plan
//	fitgluectl rebuild-strength-records --apply      # write it; prints the roundups whose story quotes old counts
//	fitgluectl rebuild-strength-records --strava --limit 1 --apply  # then the same block in Strava's descriptions
//
// --apply queues the activities whose description changed in
// ~/.local/state/fitgluectl/strength-records-strava.json; --strava works through
// that queue (so it resumes after Strava's rate limit) and keeps every
// description it replaces in strength-records-strava-before.jsonl beside it.
// --hevy-sets id=workout takes a session's sets from Hevy for the check, for a
// showcase stored without them.

type rebuildRecordsFlags struct {
	export   exportSiteFlags
	apply    bool
	verbose  bool
	strava   bool
	limit    int
	hevySets map[string]string
}

func parseRebuildRecordsFlags(args []string, stderr io.Writer) (*rebuildRecordsFlags, error) {
	f := &rebuildRecordsFlags{hevySets: map[string]string{}}
	fs := flag.NewFlagSet("rebuild-strength-records", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.export.slug, "slug", "james", "showcase profile slug")
	fs.StringVar(&f.export.project, "project", defaultProject, "GCP project holding Firestore")
	fs.StringVar(&f.export.bucket, "bucket", "", "showcase-assets bucket (default <project>-showcase-assets)")
	fs.BoolVar(&f.apply, "apply", false, "write (default: print the plan only)")
	fs.BoolVar(&f.verbose, "v", false, "list every record set, in order")
	fs.BoolVar(&f.strava, "strava", false, "rewrite the records block of the queued activities on Strava")
	fs.IntVar(&f.limit, "limit", 0, "with --strava, stop after this many (0: all)")
	fs.Func("hevy-sets", "showcaseID=hevyWorkoutID: check this session with its Hevy sets (repeatable)", func(v string) error {
		id, workout, ok := strings.Cut(v, "=")
		if !ok || id == "" || workout == "" {
			return errors.New("want showcaseID=hevyWorkoutID")
		}
		f.hevySets[id] = workout
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if f.export.bucket == "" {
		f.export.bucket = f.export.project + "-showcase-assets"
	}
	f.export.prefix = "site/" + f.export.slug
	f.export.dryRun = !f.apply || f.strava
	f.export.concurrency = 4
	return f, nil
}

// recordsSite is the activity service's half of the rebuild.
type recordsSite interface {
	Entries(ctx context.Context, userID string) ([]*pbactivity.ShowcaseProfileEntry, error)
	Roundups(ctx context.Context, slug string) ([]*pbactivity.ShowcaseRoundup, error)
	LoadRecordsActivity(ctx context.Context, e *pbactivity.ShowcaseProfileEntry) (*activity.RecordsActivity, error)
	SaveRecordsActivity(ctx context.Context, a *activity.RecordsActivity) error
	SetRoundupStrengthRecords(ctx context.Context, userID string, r *pbactivity.ShowcaseRoundup, events []activity.RecordEvent) (bool, error)
	SaveRoundupRecords(ctx context.Context, r *pbactivity.ShowcaseRoundup) error
}

type recordStore interface {
	ListPersonalRecords(ctx context.Context, userID string) ([]*pbuser.PersonalRecord, error)
	SetPersonalRecord(ctx context.Context, userID string, r *pbuser.PersonalRecord) error
	DeletePersonalRecord(ctx context.Context, userID, recordType string) error
}

// strengthRebuild is the plan: every change, computed without writing.
type strengthRebuild struct {
	changed     []*activity.RecordsActivity
	roundups    []*pbactivity.ShowcaseRoundup
	remove      []string
	set         map[string]*pbuser.PersonalRecord
	old         map[string]*pbuser.PersonalRecord
	events      []activity.RecordEvent
	texts       map[string][]string // showcase id -> its new record lines
	descChanged []string
	sessions    int
}

type setsLoader func(ctx context.Context, workoutID string) ([]*pbactivity.StrengthSet, error)

func planStrengthRebuild(ctx context.Context, site recordsSite, db recordStore, userID, slug string, hevySets map[string]string, sets setsLoader, out io.Writer) (*strengthRebuild, error) {
	entries, err := site.Entries(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("entries: %w", err)
	}
	loaded := make([]*activity.RecordsActivity, len(entries))
	errs := make([]error, len(entries))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i, e := range entries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			loaded[i], errs[i] = site.LoadRecordsActivity(ctx, e)
		}()
	}
	wg.Wait()
	// A session that cannot be read would leave a hole in the history: stop.
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	sort.SliceStable(loaded, func(i, j int) bool { return loaded[i].Start().Before(loaded[j].Start()) })

	p := &strengthRebuild{old: map[string]*pbuser.PersonalRecord{}, texts: map[string][]string{}}
	data := make([]*pbactivity.StandardizedActivity, len(loaded))
	for i, a := range loaded {
		d := a.Data()
		if d == nil {
			fmt.Fprintf(out, "no activity data: %s (%s)\n", a.Doc.ShowcaseId, a.Doc.ActivityType)
			d = &pbactivity.StandardizedActivity{}
		}
		if w := hevySets[a.Doc.ShowcaseId]; w != "" {
			ss, err := sets(ctx, w)
			if err != nil {
				return nil, fmt.Errorf("hevy sets for %s: %w", a.Doc.ShowcaseId, err)
			}
			d = &pbactivity.StandardizedActivity{ExternalId: d.ExternalId, Type: d.Type,
				Sessions: []*pbactivity.Session{{StartTime: a.Doc.StartTime, StrengthSets: ss}}}
		}
		data[i] = d
	}
	results, final, err := personal_records.ReplayStrength(ctx, data)
	if err != nil {
		return nil, err
	}
	p.set = final

	for i, a := range loaded {
		for _, r := range results[i] {
			p.events = append(p.events, activity.RecordEvent{At: recordsAt(data[i], a), Result: r})
			p.texts[a.Doc.ShowcaseId] = append(p.texts[a.Doc.ShowcaseId], r.DisplayMessage)
		}
		if len(results[i]) > 0 {
			p.sessions++
		}
		desc := a.Doc.Description
		a.SetStrengthRecords(results[i])
		if a.Changed() {
			p.changed = append(p.changed, a)
		}
		if a.Doc.Description != desc {
			p.descChanged = append(p.descChanged, a.Doc.ShowcaseId)
		}
	}

	olds, err := db.ListPersonalRecords(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("records: %w", err)
	}
	for _, r := range olds {
		if !personal_records.IsStrengthRecord(r.RecordType) {
			continue
		}
		p.old[r.RecordType] = r
		if final[r.RecordType] == nil {
			p.remove = append(p.remove, r.RecordType)
		}
	}
	sort.Strings(p.remove)

	roundups, err := site.Roundups(ctx, slug)
	if err != nil {
		return nil, fmt.Errorf("roundups: %w", err)
	}
	for _, r := range roundups {
		changed, err := site.SetRoundupStrengthRecords(ctx, userID, r, p.events)
		if err != nil {
			return nil, err
		}
		if changed {
			p.roundups = append(p.roundups, r)
		}
	}
	return p, nil
}

// recordsAt is when a session's records count: its data's start, as the live
// check stamps them, else the showcase's.
func recordsAt(d *pbactivity.StandardizedActivity, a *activity.RecordsActivity) time.Time {
	if len(d.GetSessions()) > 0 && d.Sessions[0].StartTime != nil {
		return d.Sessions[0].StartTime.AsTime()
	}
	return a.Start()
}

func (p *strengthRebuild) print(out io.Writer, verbose bool) {
	if verbose {
		for _, e := range p.events {
			fmt.Fprintf(out, "%s  %s\n", e.At.Format("2006-01-02"), e.Result.DisplayMessage)
		}
		for _, k := range sortedKeys(p.old, p.set) {
			fmt.Fprintf(out, "%-60s %s -> %s\n", k, recordText(p.old[k]), recordText(p.set[k]))
		}
	}
	beaten := 0
	for _, e := range p.events {
		if e.Result.PreviousValue != nil {
			beaten++
		}
	}
	keys := make([]string, 0, len(p.roundups))
	for _, r := range p.roundups {
		keys = append(keys, r.PeriodKey)
	}
	fmt.Fprintf(out, "lift records: %d stored, %d after (%d removed)\n", len(p.old), len(p.set), len(p.remove))
	fmt.Fprintf(out, "history: %d records set in %d sessions, %d of them beating an earlier one\n", len(p.events), p.sessions, beaten)
	fmt.Fprintf(out, "activities to rewrite: %d (%d with a changed description)\n", len(p.changed), len(p.descChanged))
	fmt.Fprintf(out, "roundups to rewrite: %d %s\n", len(keys), strings.Join(keys, " "))
}

func recordText(r *pbuser.PersonalRecord) string {
	if r == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f %s (%s)", r.Value, r.Unit, r.GetAchievedAt().AsTime().Format("2006-01-02"))
}

func sortedKeys(ms ...map[string]*pbuser.PersonalRecord) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range ms {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

func applyStrengthRebuild(ctx context.Context, site recordsSite, db recordStore, userID string, p *strengthRebuild, out io.Writer) error {
	for _, k := range p.remove {
		if err := db.DeletePersonalRecord(ctx, userID, k); err != nil {
			return fmt.Errorf("delete record %s: %w", k, err)
		}
	}
	for k, r := range p.set {
		if err := db.SetPersonalRecord(ctx, userID, r); err != nil {
			return fmt.Errorf("set record %s: %w", k, err)
		}
	}
	for _, a := range p.changed {
		if err := site.SaveRecordsActivity(ctx, a); err != nil {
			return fmt.Errorf("%w (re-run to continue)", err)
		}
	}
	for _, r := range p.roundups {
		if err := site.SaveRoundupRecords(ctx, r); err != nil {
			return fmt.Errorf("%w (re-run to continue)", err)
		}
	}
	fmt.Fprintf(out, "written: %d records, %d activities, %d roundups\n", len(p.set), len(p.changed), len(p.roundups))
	return nil
}

func recordsStatePath(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".local", "state", "fitgluectl")
	return filepath.Join(dir, name), os.MkdirAll(dir, 0o755)
}

func readStravaQueue(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	return ids, json.Unmarshal(raw, &ids)
}

func writeStravaQueue(path string, ids []string) error {
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// stravaBefore is one line of the undo log.
type stravaBefore struct {
	ShowcaseID string    `json:"showcaseId"`
	StravaID   string    `json:"stravaId"`
	At         time.Time `json:"at"`
	Before     string    `json:"before"`
}

// rewriteStravaRecords gives one Strava activity's description the new records
// block and nothing else. It reports whether the description needed it.
func rewriteStravaRecords(ctx context.Context, c *stravaPhotoClient, showcaseID, stravaID string, messages []string, apply bool, undo io.Writer) (bool, error) {
	raw, err := c.get(ctx, "/activities/"+stravaID)
	if err != nil {
		return false, err
	}
	var got struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return false, err
	}
	want := personal_records.RewriteStrengthLines(got.Description, messages)
	if want == got.Description || !apply {
		return want != got.Description, nil
	}
	if err := json.NewEncoder(undo).Encode(stravaBefore{showcaseID, stravaID, time.Now().UTC(), got.Description}); err != nil {
		return true, fmt.Errorf("undo log: %w", err)
	}
	body, err := json.Marshal(map[string]string{"description": want})
	if err != nil {
		return true, err
	}
	_, err = c.do(ctx, http.MethodPut, "/activities/"+stravaID, body)
	return true, err
}

func rebuildStrengthRecordsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, err := parseRebuildRecordsFlags(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	site, err := openLiveSite(ctx, &f.export, stderr)
	if err != nil {
		return err
	}
	defer site.close()
	fsc, err := firestore.NewClient(ctx, f.export.project)
	if err != nil {
		return fmt.Errorf("store client: %w", err)
	}
	defer fsc.Close()
	db := infradb.NewFirestoreAdapter(fsc)
	prof, err := site.source.Profile(ctx, f.export.slug)
	if err != nil {
		return fmt.Errorf("profile %q: %w", f.export.slug, err)
	}
	uid := prof.GetUserId()
	hevy := func(ctx context.Context, workoutID string) ([]*pbactivity.StrengthSet, error) {
		integ, err := user.NewFirestoreStore(fsc).GetIntegrations(ctx, uid)
		if err != nil {
			return nil, err
		}
		key := integ.GetHevy().GetApiKey()
		if key == "" {
			return nil, errors.New("hevy is not connected")
		}
		pl, err := hevymap.FetchPayload(ctx, &http.Client{Timeout: 30 * time.Second}, hevymap.APIBase, key, workoutID, uid)
		if err != nil {
			return nil, err
		}
		var out []*pbactivity.StrengthSet
		for _, s := range pl.StandardizedActivity.GetSessions() {
			out = append(out, s.StrengthSets...)
		}
		return out, nil
	}
	rs := recordsAdapter{site.source.Service, site}
	plan, err := planStrengthRebuild(ctx, rs, db, uid, f.export.slug, f.hevySets, hevy, stdout)
	if err != nil {
		return err
	}
	queue, err := recordsStatePath("strength-records-strava.json")
	if err != nil {
		return err
	}
	if !f.strava {
		plan.print(stdout, f.verbose)
		if !f.apply {
			fmt.Fprintln(stdout, "dry run: nothing written; --apply writes it")
			return nil
		}
		waiting, err := readStravaQueue(queue)
		if err != nil {
			return err
		}
		for _, id := range plan.descChanged {
			if !slices.Contains(waiting, id) {
				waiting = append(waiting, id)
			}
		}
		// Before the writes: a run that dies half way must not lose them.
		if err := writeStravaQueue(queue, waiting); err != nil {
			return err
		}
		return applyStrengthRebuild(ctx, rs, db, uid, plan, stdout)
	}

	if len(plan.changed) > 0 {
		return errors.New("the stored records are not rebuilt yet: run --apply (with the same --hevy-sets) before --strava")
	}
	waiting, err := readStravaQueue(queue)
	if err != nil {
		return err
	}
	undoPath, err := recordsStatePath("strength-records-strava-before.jsonl")
	if err != nil {
		return err
	}
	undo, err := os.OpenFile(undoPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer undo.Close()
	ts := oauth.NewFirestoreTokenSourceFromDB(db, uid, "strava")
	client := &stravaPhotoClient{
		BaseURL: stravamap.APIBase,
		Token: func(ctx context.Context) (string, error) {
			tok, err := ts.Token(ctx)
			if err != nil {
				return "", err
			}
			return tok.AccessToken, nil
		},
		HTTP: &http.Client{Timeout: 30 * time.Second}, Now: time.Now, Sleep: time.Sleep,
		Logf: func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) },
	}
	var left []string
	done := 0
	for i, id := range waiting {
		if f.limit > 0 && done >= f.limit {
			left = append(left, waiting[i:]...)
			break
		}
		sc, err := site.source.Showcase(ctx, id)
		if err != nil {
			return err
		}
		sid, err := site.source.StravaActivityID(ctx, sc)
		if err != nil {
			return err
		}
		if sid == "" { // an older run did not record its upload: match by time
			dur := time.Duration(0)
			if ss := sc.GetActivityData().GetSessions(); len(ss) > 0 {
				dur = time.Duration(ss[0].TotalElapsedTime * float64(time.Second))
			}
			sid, err = client.FindByTime(ctx, sc.GetStartTime().AsTime(), dur)
		}
		if err == nil && sid == "" {
			fmt.Fprintf(stdout, "%s: no Strava copy\n", id)
			continue
		}
		var changed bool
		if err == nil {
			changed, err = rewriteStravaRecords(ctx, client, id, sid, plan.texts[id], f.apply, undo)
		}
		switch {
		case errors.Is(err, errStravaDailyLimit):
			left = append(left, waiting[i:]...)
			fmt.Fprintln(stdout, err)
		case err != nil:
			left = append(left, id)
			fmt.Fprintf(stdout, "%s strava %s: %v\n", id, sid, err)
			continue
		default:
			done++
			fmt.Fprintf(stdout, "%s strava %s: %s\n", id, sid, map[bool]string{true: "records block rewritten", false: "already right"}[changed])
			if f.apply {
				if err := writeStravaQueue(queue, append(append([]string{}, left...), waiting[i+1:]...)); err != nil {
					return err
				}
			}
			continue
		}
		break
	}
	if f.apply {
		if err := writeStravaQueue(queue, left); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "strava: %d checked, %d left in the queue%s\n", done, len(left), map[bool]string{false: " (dry run, nothing written)"}[f.apply])
	return nil
}

// recordsAdapter joins the store's listings to the service's records halves.
type recordsAdapter struct {
	*activity.Service
	site *liveSite
}

func (a recordsAdapter) Entries(ctx context.Context, userID string) ([]*pbactivity.ShowcaseProfileEntry, error) {
	return a.site.source.Entries(ctx, userID)
}

func (a recordsAdapter) Roundups(ctx context.Context, slug string) ([]*pbactivity.ShowcaseRoundup, error) {
	return a.site.source.Roundups(ctx, slug)
}
