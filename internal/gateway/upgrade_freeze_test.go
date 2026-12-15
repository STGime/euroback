package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUpgradeFreeze_ReadsPassWritesRefused(t *testing.T) {
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		if !readOnlyMethod(m) {
			t.Errorf("%s counted as a write", m)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if readOnlyMethod(m) {
			t.Errorf("%s counted as read only", m)
		}
	}
	rec := httptest.NewRecorder()
	writeUpgradeFrozen(rec)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), `"error":"project_upgrading"`) {
		t.Errorf("freeze answer = %d %q %q", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	// No developer pool (dev mode): nothing to check, nothing frozen.
	if upgradeFrozen(context.Background(), nil, "p") {
		t.Error("frozen without a pool")
	}
}
