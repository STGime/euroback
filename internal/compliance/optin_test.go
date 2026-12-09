package compliance

import (
	"fmt"
	"testing"
)

func TestOptInOnly(t *testing.T) {
	for _, tc := range []struct {
		features []string
		want     bool
	}{
		{nil, false},
		{[]string{"database"}, false},
		{[]string{"oauth_apple"}, true},
		{[]string{"sms"}, true},
		{[]string{"oauth_google", "storage"}, false},
	} {
		got, by := optInOnly(tc.features)
		if got != tc.want || (got && fmt.Sprint(by) != fmt.Sprint(tc.features)) {
			t.Errorf("optInOnly(%v) = %v, %v; want %v", tc.features, got, by, tc.want)
		}
	}
}

func TestOAuthFeaturesAreOptIn(t *testing.T) {
	for _, o := range oauthFeatures {
		if ok, _ := optInOnly([]string{o.feature}); !ok {
			t.Errorf("%s is not in OptInFeatures", o.feature)
		}
	}
}
