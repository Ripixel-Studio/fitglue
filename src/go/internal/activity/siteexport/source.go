package siteexport

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fitglue/server/src/go/internal/activity"
	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbpipeline "github.com/fitglue/server/src/go/pkg/types/pb/models/pipeline"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
	pbsvc "github.com/fitglue/server/src/go/pkg/types/pb/services/activity"
)

// ServiceSource reads through the activity service — the same code path the
// public showcase pages use — so hydration, owner metadata and topPrs come out
// exactly as api-public serves them (contract §2, §3.1).
type ServiceSource struct {
	Service *activity.Service
	Store   activity.ActivityStore
	// Visibility gates Strava links on the Strava activity being visible to everyone.
	// Nil means unknown for every activity, so no Strava link is exported.
	Visibility *StravaVisibility
}

// profilePage is the page requested from GetPublicShowcaseProfile. The export
// discards profile.entries (it lists every entry itself), so the page does not
// matter for content; page 1 additionally kicks off a background Firestore
// write (the lazy streak-history backfill) which a read-only export — and a
// --dry-run in particular — must not trigger.
const profilePage = 2

func (s ServiceSource) Profile(ctx context.Context, slug string) (*pbactivity.ShowcaseProfile, error) {
	res, err := s.Service.GetPublicShowcaseProfile(ctx, &pbsvc.GetPublicShowcaseProfileRequest{Slug: slug, Page: profilePage})
	if err != nil {
		return nil, err
	}
	return res.Profile, nil
}

func (s ServiceSource) Entries(ctx context.Context, userID string) ([]*pbactivity.ShowcaseProfileEntry, error) {
	return s.Store.ListShowcaseProfileEntries(ctx, userID)
}

func (s ServiceSource) Showcase(ctx context.Context, showcaseID string) (*pbactivity.ShowcasedActivity, error) {
	sc, err := s.Service.GetPublicShowcase(ctx, &pbsvc.GetPublicShowcaseRequest{ShowcaseId: showcaseID})
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	return sc, err
}

func (s ServiceSource) Roundups(ctx context.Context, slug string) ([]*pbactivity.ShowcaseRoundup, error) {
	return s.Store.ListAllRoundups(ctx, slug)
}

func (s ServiceSource) Roundup(ctx context.Context, slug, periodKey string) (*pbactivity.ShowcaseRoundup, error) {
	return s.Store.GetRoundup(ctx, slug, periodKey)
}

// StravaID returns the id of the Strava page to link for sc, only when Strava says
// that activity is visible to everyone (otherwise ""). No Strava call happens for
// an activity with no Strava copy, and none for one whose answer is cached.
func (s ServiceSource) StravaID(ctx context.Context, sc *pbactivity.ShowcasedActivity) (string, error) {
	if sc == nil || s.Visibility == nil {
		return "", nil
	}
	o := &ownerOf{store: s.Store, showcaseID: sc.ShowcaseId}
	id, err := s.stravaActivityID(ctx, sc, o)
	if err != nil || id == "" {
		return "", err
	}
	pub, err := s.Visibility.Public(ctx, id, o.get)
	if err != nil || !pub {
		return "", err
	}
	return id, nil
}

// StravaActivityID is sc's Strava activity, whatever its visibility: the
// activity's own id when it came from Strava, else the successful Strava upload
// of its pipeline run (Hevy activities); "" when there is none. No Firestore read
// happens for a Strava-sourced activity.
func (s ServiceSource) StravaActivityID(ctx context.Context, sc *pbactivity.ShowcasedActivity) (string, error) {
	if sc == nil {
		return "", nil
	}
	return s.stravaActivityID(ctx, sc, &ownerOf{store: s.Store, showcaseID: sc.ShowcaseId})
}

// ownerOf reads a showcase's owner once, on first use.
type ownerOf struct {
	store      activity.ActivityStore
	showcaseID string
	uid        string
}

func (o *ownerOf) get(ctx context.Context) (string, error) {
	if o.uid != "" {
		return o.uid, nil
	}
	_, uid, err := o.store.GetPublicShowcase(ctx, o.showcaseID)
	o.uid = uid
	return uid, err
}

func (s ServiceSource) stravaActivityID(ctx context.Context, sc *pbactivity.ShowcasedActivity, o *ownerOf) (string, error) {
	var id string
	switch linkSource(sc) {
	case pbactivity.ActivitySource_SOURCE_STRAVA:
		id = sc.GetActivityData().GetExternalId()
	case pbactivity.ActivitySource_SOURCE_HEVY:
		if sc.GetPipelineExecutionId() == "" {
			return "", nil
		}
		uid, err := o.get(ctx)
		if err != nil || uid == "" {
			return "", err
		}
		run, err := s.Store.GetPipelineRun(ctx, uid, sc.GetPipelineExecutionId())
		if err != nil || run == nil {
			return "", err
		}
		for _, d := range run.GetDestinations() {
			if d.GetDestination() == pbplugin.DestinationType_DESTINATION_STRAVA &&
				d.GetStatus() == pbpipeline.DestinationStatus_DESTINATION_STATUS_SUCCESS {
				id = d.GetExternalId()
			}
		}
	}
	if !stravaIDRe.MatchString(id) {
		return "", nil
	}
	return id, nil
}

// siblingWindow is how far apart two showcases of one race may start: a race-timing
// app stamps the gun time, the watch whenever it was started.
const siblingWindow = 20 * time.Minute

// siblingPage is the page size for listing the user's showcases.
const siblingPage = 500

// OfficialSibling finds the showcase that carries sc's race's official splits: one of
// the user's showcases (with or without a profile entry) whose own description has an
// official split block and which started within siblingWindow of sc. Only same-day
// candidates are hydrated for their start time.
func (s ServiceSource) OfficialSibling(ctx context.Context, sc *pbactivity.ShowcasedActivity) (*pbactivity.ShowcasedActivity, error) {
	start := showcaseStart(sc)
	if sc == nil || start.IsZero() || s.Store == nil {
		return nil, nil
	}
	uid, err := (&ownerOf{store: s.Store, showcaseID: sc.ShowcaseId}).get(ctx)
	if err != nil || uid == "" {
		return nil, err
	}
	day := start.UTC().Format("2006-01-02")
	var offset int32
	for {
		page, _, err := s.Store.ListShowcasedActivitiesByUser(ctx, uid, siblingPage, offset)
		if err != nil {
			return nil, err
		}
		for _, c := range page {
			if c == nil || c.ShowcaseId == sc.ShowcaseId || !HasOfficialSplits(c) {
				continue
			}
			cs := showcaseStart(c)
			if cs.IsZero() {
				if !strings.HasSuffix(c.ShowcaseId, day) {
					continue
				}
				full, err := s.Showcase(ctx, c.ShowcaseId)
				if err != nil || full == nil {
					continue
				}
				c, cs = full, showcaseStart(full)
			}
			if d := cs.Sub(start); !cs.IsZero() && d < siblingWindow && d > -siblingWindow {
				return c, nil
			}
		}
		if len(page) < siblingPage {
			return nil, nil
		}
		offset += int32(len(page))
	}
}

// showcaseStart is the showcase's start time, from the document or its activity data.
func showcaseStart(sc *pbactivity.ShowcasedActivity) time.Time {
	if sc == nil {
		return time.Time{}
	}
	if sc.StartTime != nil {
		return sc.StartTime.AsTime()
	}
	if sc.ActivityData != nil && sc.ActivityData.StartTime != nil {
		return sc.ActivityData.StartTime.AsTime()
	}
	return time.Time{}
}
