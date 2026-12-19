package jobs

import (
	"encoding/json"
	"strings"
	"testing"
)

// Plan is for the upgrade's direct call only: it must stay out of the job's
// JSON, or River's ByArgs uniqueness (create + retry paths) would change.
func TestProvisionTeamDatabaseArgs_PlanNotInJSON(t *testing.T) {
	b, err := json.Marshal(ProvisionTeamDatabaseArgs{ProjectID: "p", Slug: "s", Provider: "scaleway", Region: "fr-par", Size: "dev", Plan: "pro_plus"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "pro_plus") || strings.Contains(string(b), `"plan"`) {
		t.Fatalf("plan in the job JSON: %s", b)
	}
}
