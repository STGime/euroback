package functions

import "testing"

func TestRunnersFor(t *testing.T) {
	both := Runners{Default: "http://functions:8000", Free: "http://functions-free:8000"}
	for plan, want := range map[string]string{
		"free":       both.Free,
		"":           both.Free,
		"pro":        both.Default,
		"pro_plus":   both.Default,
		"team":       both.Default,
		"legal_team": both.Default,
		"Free":       both.Default, // only the exact plan names
		"enterprise": both.Default, // unknown plans stay on the default runner
	} {
		if got := both.For(plan); got != want {
			t.Errorf("For(%q) = %q, want %q", plan, got, want)
		}
	}
	only := Runners{Default: "http://functions:8000"}
	for _, plan := range []string{"free", "", "pro"} {
		if got := only.For(plan); got != only.Default {
			t.Errorf("no Free runner: For(%q) = %q, want the default", plan, got)
		}
	}
}
