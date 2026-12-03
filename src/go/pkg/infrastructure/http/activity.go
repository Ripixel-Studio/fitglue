package httputil

import (
	"fmt"
	"net/http"

	fitglueerrors "github.com/fitglue/server/src/go/pkg/errors"
)

// CheckExistingActivity classifies the response to a destination's "GET the activity
// before updating it" request. It returns nil for 200 and reads nothing.
//
// A 404 means the activity is gone on the provider (deleted after FitGlue ingested or
// uploaded it — e.g. a duplicate removed on Strava while its run sat paused): that is
// a typed ACTIVITY_NOT_FOUND, which the destination executor records as SKIPPED and
// logs at warn rather than as a code fault. Anything else is a typed *HTTPError.
// Either way the body is consumed and closed.
func CheckExistingActivity(resp *http.Response, provider, activityID string) error {
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		cause := WrapResponseError(resp, "GET activity failed")
		return fitglueerrors.ErrActivityNotFound.
			WithMessage(fmt.Sprintf("%s activity %s no longer exists", provider, activityID)).
			WithMetadata("provider", provider).
			WithMetadata("activity_id", activityID).
			WithCause(cause)
	}
	return WrapResponseError(resp, "GET activity failed")
}
