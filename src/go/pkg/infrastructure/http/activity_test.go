package httputil

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	fitglueerrors "github.com/fitglue/server/src/go/pkg/errors"
)

func resp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestCheckExistingActivity_OK(t *testing.T) {
	if err := CheckExistingActivity(resp(200, `{"name":"x"}`), "Strava", "1"); err != nil {
		t.Fatalf("200: got %v, want nil", err)
	}
}

// Strava's answer for an activity deleted after ingest (SERVER-11, 3 Dec 2026).
func TestCheckExistingActivity_404IsTypedNotFound(t *testing.T) {
	err := CheckExistingActivity(resp(404, `{"message":"Record Not Found","errors":[]}`), "Strava", "21212850461")
	var fg *fitglueerrors.FitGlueError
	if !errors.As(err, &fg) || fg.Code != fitglueerrors.CodeActivityNotFound {
		t.Fatalf("404: got %v, want ACTIVITY_NOT_FOUND", err)
	}
	if fg.Retryable {
		t.Error("a deleted activity must not be retried")
	}
	if !strings.Contains(err.Error(), "21212850461") || !strings.Contains(err.Error(), "Record Not Found") {
		t.Errorf("message lost the id or body: %q", err.Error())
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 404 {
		t.Errorf("cause should stay an inspectable *HTTPError 404, got %v", err)
	}
}

func TestCheckExistingActivity_OtherStatusIsHTTPError(t *testing.T) {
	for _, status := range []int{401, 500} {
		err := CheckExistingActivity(resp(status, "boom"), "Strava", "1")
		var fg *fitglueerrors.FitGlueError
		if errors.As(err, &fg) {
			t.Errorf("%d: must not be a not-found, got %v", status, err)
		}
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != status {
			t.Errorf("%d: got %v, want *HTTPError", status, err)
		}
	}
}
