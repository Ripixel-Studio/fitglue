package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fitglue/server/src/go/internal/infra"
	"github.com/fitglue/server/src/go/internal/pipeline"
	tagger "github.com/fitglue/server/src/go/internal/pipeline/enricher/providers/hybrid_race_tagger"
	shared "github.com/fitglue/server/src/go/pkg"
	firestore "github.com/fitglue/server/src/go/pkg/docstore"
	"github.com/fitglue/server/src/go/pkg/hyrox"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	infradb "github.com/fitglue/server/src/go/pkg/infrastructure/database"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	pbsvc "github.com/fitglue/server/src/go/pkg/types/pb/services/pipeline"
)

// hyroxCheckFlags are `hyrox-results check`'s flags.
type hyroxCheckFlags struct {
	dryRun      bool
	project     string
	pipelineURL string
}

// hyroxCheckOpener opens the store the checker lists inputs from and the submit it
// resolves them through (nil-safe to ignore on a dry run).
type hyroxCheckOpener func(ctx context.Context, f *hyroxCheckFlags) (shared.Database, func(context.Context, *pbsvc.SubmitInputRequest) error, func(), error)

type hyroxResultsDeps struct {
	client    func() *hyroxresults.Client
	openCheck hyroxCheckOpener
}

var liveHyroxResultsDeps = hyroxResultsDeps{
	client: func() *hyroxresults.Client {
		return &hyroxresults.Client{HTTP: &http.Client{Timeout: 15 * time.Second}}
	},
	openCheck: openLiveHyroxCheck,
}

// hyroxResultsCommand:
//
//	hyrox-results lookup --date 2026-12-03 --venue "London ExCEL" --division H_ --start 09:30:24 --name "Surname|Firstname" [--gender men]
//	hyrox-results check [--dry-run]
//
// lookup asks the official results site (no store access) and prints the block and
// title the checker would submit. check runs one checker pass against the store.
func hyroxResultsCommand(ctx context.Context, args []string, stdout, stderr io.Writer, deps hyroxResultsDeps) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: fitgluectl hyrox-results lookup|check [flags]")
		return errors.New("hyrox-results: lookup or check")
	}
	switch args[0] {
	case "lookup":
		return hyroxLookup(ctx, args[1:], stdout, stderr, deps)
	case "check":
		return hyroxCheck(ctx, args[1:], stdout, stderr, deps)
	default:
		fmt.Fprintln(stderr, "usage: fitgluectl hyrox-results lookup|check [flags]")
		return fmt.Errorf("hyrox-results: unknown subcommand %q", args[0])
	}
}

var londonTZ = func() *time.Location {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return time.UTC
	}
	return loc
}()

// divisionFor is the division a results-site prefix names for a gender ("men",
// "women", "mixed").
func divisionFor(prefix, gender string) (hyrox.Division, bool) {
	pro := prefix == "HPRO_" || prefix == "HDP_"
	doubles := prefix == "HD_" || prefix == "HDP_" || prefix == "HMR_"
	g := strings.ToLower(strings.TrimSpace(gender))
	if prefix == "HMR_" {
		g = "mixed"
	}
	for _, d := range hyrox.Divisions {
		if d.Gender == g && d.Doubles == doubles && d.Pro == pro {
			return d, true
		}
	}
	return hyrox.Division{}, false
}

func hyroxLookup(ctx context.Context, args []string, stdout, stderr io.Writer, deps hyroxResultsDeps) error {
	fs := flag.NewFlagSet("hyrox-results lookup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	date := fs.String("date", "", "race day, 2006-01-02")
	venue := fs.String("venue", "", `venue as the calendar names it, e.g. "London ExCEL"`)
	prefix := fs.String("division", "H_", "results-site division prefix: H_, HPRO_, HD_, HDP_, HMR_")
	start := fs.String("start", "", "activity start, London time of day 15:04:05")
	name := fs.String("name", "", `required: athlete as the results site lists them, "Surname|Firstname"`)
	gender := fs.String("gender", "men", "men or women (mixed for HMR_)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *date == "" || *venue == "" || *start == "" {
		fs.Usage()
		return errors.New("--date, --venue and --start are required")
	}
	surname, firstname, _ := strings.Cut(*name, "|")
	surname, firstname = strings.TrimSpace(surname), strings.TrimSpace(firstname)
	if surname == "" || firstname == "" {
		return errors.New("--name is required (Surname|Firstname)")
	}
	day, err := time.ParseInLocation("2006-01-02", *date, londonTZ)
	if err != nil {
		return fmt.Errorf("--date: %w", err)
	}
	clock, err := time.Parse("15:04:05", *start)
	if err != nil {
		return fmt.Errorf("--start: %w", err)
	}
	activityStart := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), clock.Second(), 0, londonTZ)
	div, ok := divisionFor(*prefix, *gender)
	if !ok {
		return fmt.Errorf("no division for --division %s --gender %s", *prefix, *gender)
	}
	res, err := deps.client().Find(ctx, hyroxresults.Query{
		Date:           day,
		Venue:          *venue,
		DivisionPrefix: *prefix,
		Surname:        surname,
		Firstname:      firstname,
		ActivityStart:  activityStart,
	})
	if errors.Is(err, hyroxresults.ErrNotPosted) {
		fmt.Fprintln(stdout, "not posted (no matching result yet)")
		return nil
	}
	if err != nil {
		return err
	}
	printOfficial(stdout, tagger.OfficialInputData(res, div))
	return nil
}

func printOfficial(w io.Writer, data map[string]string) {
	fmt.Fprintf(w, "title: %s\nstart: %s\n%s\n", data["title"], data["start_clock"], strings.TrimRight(data["official_block"], "\n"))
}

func hyroxCheck(ctx context.Context, args []string, stdout, stderr io.Writer, deps hyroxResultsDeps) error {
	f := &hyroxCheckFlags{}
	fs := flag.NewFlagSet("hyrox-results check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&f.dryRun, "dry-run", false, "print what would be submitted or expired; write nothing")
	fs.StringVar(&f.project, "project", envOr(projectEnv, defaultProject), "project holding the store (default $"+projectEnv+", else fitglue-server-prod)")
	fs.StringVar(&f.pipelineURL, "pipeline-url", envOr(pipelineURLEnv, "http://127.0.0.1:8104"), "pipeline service gRPC address, for SubmitInput")
	if err := fs.Parse(args); err != nil {
		return err
	}
	db, submit, cleanup, err := deps.openCheck(ctx, f)
	if err != nil {
		return err
	}
	defer cleanup()

	c := pipeline.NewHyroxChecker(db, nil, deps.client(), pipeline.HyroxResultsConfig(db), infra.NewStderrLoggerWithComponent("fitgluectl"))
	if f.dryRun {
		c.DryRun = func(in *pbpipeline.PendingInput, action string, data map[string]string) {
			race := in.ProviderMetadata["calendar_title"]
			if action == "expire" {
				fmt.Fprintf(stdout, "%s (%s): would expire (deadline passed)\n", in.ActivityId, race)
				return
			}
			fmt.Fprintf(stdout, "%s (%s): would submit\n", in.ActivityId, race)
			printOfficial(stdout, data)
		}
	} else {
		c.WithSubmit(submit)
	}
	checked, resolved, expired, err := c.RunOnce(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "checked %d, resolved %d, expired %d\n", checked, resolved, expired)
	return nil
}

// openLiveHyroxCheck opens the box's store and, unless dry-running, the pipeline
// service's SubmitInput over gRPC (the same resume path the in-process checker takes).
func openLiveHyroxCheck(ctx context.Context, f *hyroxCheckFlags) (shared.Database, func(context.Context, *pbsvc.SubmitInputRequest) error, func(), error) {
	fsc, err := firestore.NewClient(ctx, f.project)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("store client: %w", err)
	}
	db := infradb.NewFirestoreAdapter(fsc)
	if f.dryRun {
		return db, nil, func() { fsc.Close() }, nil
	}
	conn, err := infra.GRPCDial(f.pipelineURL)
	if err != nil {
		fsc.Close()
		return nil, nil, nil, fmt.Errorf("pipeline service %s: %w", f.pipelineURL, err)
	}
	client := pbsvc.NewPipelineServiceClient(conn)
	submit := func(ctx context.Context, req *pbsvc.SubmitInputRequest) error {
		_, err := client.SubmitInput(ctx, req)
		return err
	}
	return db, submit, func() { conn.Close(); fsc.Close() }, nil
}
