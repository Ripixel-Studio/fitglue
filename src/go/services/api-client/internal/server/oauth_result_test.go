package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWriteConnectResult_Success(t *testing.T) {
	w := httptest.NewRecorder()
	writeConnectResult(w, "strava", "")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Location"))
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, w.Body.String(), "Strava connected")
	assert.NotContains(t, w.Body.String(), "/app")
}

func TestWriteConnectResult_FailureNamesReasonAndRetry(t *testing.T) {
	w := httptest.NewRecorder()
	writeConnectResult(w, "googlehealth", "state_token_expired")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "Couldn&#39;t connect Google Health")
	assert.Contains(t, body, "state_token_expired")
	assert.Contains(t, body, "fitgluectl connect googlehealth")
}

func TestWriteConnectResult_EscapesProviderSuppliedText(t *testing.T) {
	// error_description comes straight from the provider's redirect query.
	w := httptest.NewRecorder()
	writeConnectResult(w, "strava", `<script>alert(1)</script>`)
	assert.NotContains(t, w.Body.String(), "<script>")
	assert.Contains(t, w.Body.String(), "&lt;script&gt;")
}

func TestProviderLabel(t *testing.T) {
	assert.Equal(t, "Strava", providerLabel("strava"))
	assert.Equal(t, "GitHub", providerLabel("github"))
	assert.Equal(t, "Provider", providerLabel(""))
}
