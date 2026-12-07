package ical_title

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fitglue/server/src/go/internal/pipeline/enricher/providers"
	"github.com/fitglue/server/src/go/pkg/bootstrap"
	"github.com/fitglue/server/src/go/pkg/domain/fit_parser"
	"github.com/fitglue/server/src/go/pkg/domain/user"
	"github.com/fitglue/server/src/go/pkg/ical"

	pbactivity "github.com/fitglue/server/src/go/pkg/types/pb/models/activity"
	pbplugin "github.com/fitglue/server/src/go/pkg/types/pb/models/plugin"
)

const defaultMinOverlapSeconds = 60

type ICalTitle struct {
	Service *bootstrap.Service

	// readers holds one calendar reader (with its feed cache) per HTTP client a test
	// injects, guarded by readersMu; production (nil client) uses ical.Default().
	readersMu sync.Mutex
	readers   map[*http.Client]*ical.Reader
}

func init() {
	providers.Register(NewICalTitle())
}

func NewICalTitle() *ICalTitle {
	return &ICalTitle{readers: make(map[*http.Client]*ical.Reader)}
}

// readerFor returns the shared reader for client, so its feed cache outlives a single enrich
// call. A nil client (production) is the process-wide reader the Hyrox tagger shares.
func (p *ICalTitle) readerFor(client *http.Client) *ical.Reader {
	if client == nil {
		return ical.Default()
	}
	p.readersMu.Lock()
	defer p.readersMu.Unlock()
	r, ok := p.readers[client]
	if !ok {
		r = ical.NewReader(client)
		p.readers[client] = r
	}
	return r
}

func (p *ICalTitle) SetService(service *bootstrap.Service) {
	p.Service = service
}

func (p *ICalTitle) Name() string {
	return "ical_title"
}

func (p *ICalTitle) ProviderType() pbplugin.EnricherProviderType {
	return pbplugin.EnricherProviderType_ENRICHER_PROVIDER_ICAL_TITLE
}

func (p *ICalTitle) Enrich(ctx context.Context, logger *slog.Logger, activity *pbactivity.StandardizedActivity, user *user.Record, inputs map[string]string, doNotRetry bool) (*providers.EnrichmentResult, error) {
	return p.enrich(ctx, logger, activity, inputs, nil, doNotRetry)
}

func (p *ICalTitle) enrich(ctx context.Context, logger *slog.Logger, activity *pbactivity.StandardizedActivity, inputs map[string]string, client *http.Client, doNotRetry bool) (*providers.EnrichmentResult, error) {
	if activity.StartTime == nil {
		return nil, fmt.Errorf("activity has no start time")
	}

	// Respect titles that were explicitly set — either embedded in the source file or provided by
	// the user at upload time. Auto-generated fallback names (e.g. "Morning Run") are NOT considered
	// explicitly set, so the calendar enricher is still allowed to override them.
	if activity.Name != "" && activity.Source == pbactivity.ActivitySource_SOURCE_FILE_UPLOAD {
		autoName := fit_parser.GenerateActivityName(activity.Type, activity.StartTime.AsTime())
		if activity.Name != autoName {
			return &providers.EnrichmentResult{
				Skipped:    true,
				SkipReason: "file-upload title already set; not overriding",
			}, nil
		}
		// Name matches the auto-generated fallback — fall through and let the calendar match override it.
	}

	urls := collectCalendarURLs(inputs)
	if len(urls) == 0 {
		return &providers.EnrichmentResult{
			Skipped:    true,
			SkipReason: "no ical_url configured",
		}, nil
	}

	minOverlap := defaultMinOverlapSeconds
	if v, ok := inputs["min_overlap_seconds"]; ok && v != "" {
		if n, err := parseInt(v); err == nil && n >= 0 {
			minOverlap = n
		}
	}
	actStart := activity.StartTime.AsTime()
	actEnd := activityEndTime(activity, actStart)

	// Try each calendar in priority order; first single-match wins.
	var firstFetchErr error
	var firstRateLimit *ical.RateLimitError
	reader := p.readerFor(client)
	minOverlapDur := time.Duration(minOverlap) * time.Second
	for i, url := range urls {
		matches, err := reader.Overlapping(ctx, url, actStart, actEnd, minOverlapDur)
		if err != nil {
			if firstFetchErr == nil {
				firstFetchErr = err
			}
			if rl, ok := err.(*ical.RateLimitError); ok && firstRateLimit == nil {
				firstRateLimit = rl
			}
			logger.Warn("ical_title: failed to fetch calendar", "url_index", i+1, "error", err)
			continue
		}

		switch len(matches) {
		case 0:
			logger.Info("ical_title: no match on calendar", "url_index", i+1, "activity_start", actStart)
			// Try next calendar in priority order.
		case 1:
			title := matches[0].Summary
			logger.Info("ical_title: matched event", "url_index", i+1, "title", title)
			return &providers.EnrichmentResult{Name: title}, nil
		default:
			// Multiple matches are ambiguous — stop and skip rather than guessing.
			logger.Info("ical_title: multiple events overlap on calendar, skipping", "url_index", i+1, "count", len(matches))
			return &providers.EnrichmentResult{
				Skipped:    true,
				SkipReason: fmt.Sprintf("%d calendar events overlap this activity; cannot determine a single title", len(matches)),
			}, nil
		}
	}

	logger.Info("ical_title: no overlapping events found in any calendar", "activity_start", actStart)

	// A rate-limited feed is a transient condition, not a pipeline failure. Ask the
	// pipeline to retry after the server's back-off rather than marking the run FAILED
	// (which pages Sentry and notifies the user). Once the retry budget is exhausted the
	// orchestrator calls us with doNotRetry, at which point we skip cleanly.
	if firstRateLimit != nil {
		if doNotRetry {
			return &providers.EnrichmentResult{
				Skipped:    true,
				SkipReason: "calendar feed rate-limited; gave up after retries",
			}, nil
		}
		backoff := firstRateLimit.RetryAfter
		if backoff <= 0 {
			backoff = ical.DefaultRateLimitBackoff
		}
		return nil, providers.NewRetryableError(firstRateLimit, backoff, "ical feed rate-limited (HTTP 429/503)")
	}

	if firstFetchErr != nil {
		return nil, firstFetchErr
	}
	return &providers.EnrichmentResult{
		Skipped:    true,
		SkipReason: "no calendar event overlaps this activity",
	}, nil
}

// collectCalendarURLs returns iCal feed URLs from inputs in priority order.
// Reads ical_url (primary), then ical_url_2 and ical_url_3.
func collectCalendarURLs(inputs map[string]string) []string {
	var urls []string
	for _, key := range []string{"ical_url", "ical_url_2", "ical_url_3"} {
		if u := strings.TrimSpace(inputs[key]); u != "" {
			urls = append(urls, u)
		}
	}
	return urls
}

func activityEndTime(activity *pbactivity.StandardizedActivity, start time.Time) time.Time {
	if len(activity.Sessions) > 0 && activity.Sessions[0].TotalElapsedTime > 0 {
		return start.Add(time.Duration(activity.Sessions[0].TotalElapsedTime) * time.Second)
	}
	return start.Add(time.Hour)
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}
