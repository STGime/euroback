package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestHandleGetConfig_ProPlusRenewal: in allowlist mode an existing Pro+
// project can still be paid for (pro_plus_renewal) while buying a new
// one depends on the caller (pro_plus_checkout; no caller here, so no).
func TestHandleGetConfig_ProPlusRenewal(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		cfg                   Config
		wantCheckout, wantRen bool
	}{
		{"off", Config{}, false, false},
		{"allowlist", Config{ProPlusCheckoutEnabled: true, ProPlusAllowlistOnly: true}, false, true},
		{"on", Config{ProPlusCheckoutEnabled: true}, false, true}, // no signed-in caller in this request
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(nil, nil, tc.cfg, true)
			rec := httptest.NewRecorder()
			HandleGetConfig(svc)(rec, httptest.NewRequest(http.MethodGet, "/platform/billing/config", nil))
			var got configResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.ProPlusCheckout != tc.wantCheckout || got.ProPlusRenewal != tc.wantRen {
				t.Errorf("pro_plus_checkout=%v pro_plus_renewal=%v, want %v %v",
					got.ProPlusCheckout, got.ProPlusRenewal, tc.wantCheckout, tc.wantRen)
			}
		})
	}
}
