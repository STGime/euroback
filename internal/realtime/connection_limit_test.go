package realtime

import "testing"

func TestConnectionLimit(t *testing.T) {
	cases := []struct {
		plan      string
		planLimit int
		want      int
	}{
		{"free", 0, 100},       // lookup failed: built-in floor
		{"free", 50, 100},      // plan_limits lower than before: never lowered
		{"pro", 10000, 10000},  //
		{"team", 50000, 50000}, // plan_limits raises Team above the paid floor
		{"team", 0, 10000},     //
		{"unknown", 500, 500},  // unknown plan: Free floor, raised by its row
		{"legal_team", 50000, 50000},
	}
	for _, c := range cases {
		if got := connectionLimit(c.plan, c.planLimit); got != c.want {
			t.Errorf("connectionLimit(%q, %d) = %d, want %d", c.plan, c.planLimit, got, c.want)
		}
	}
}
