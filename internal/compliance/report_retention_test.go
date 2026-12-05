package compliance

import "testing"

func TestBuildProcessingActivities_RequestLogRetention(t *testing.T) {
	for days, want := range map[int]string{0: "1 day", 1: "1 day", 7: "7 days", 90: "90 days"} {
		got := ""
		for _, a := range buildProcessingActivities(map[string]bool{}, days) {
			if a.Activity == "Request logging" {
				got = a.Retention
			}
		}
		if got != want {
			t.Errorf("retention for %d days = %q, want %q", days, got, want)
		}
	}
}
