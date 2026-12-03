package gateway

import "testing"

func TestIsFunctionInvokePath(t *testing.T) {
	for p, want := range map[string]bool{
		"/v1/functions/sleep-probe": true,
		"/v1/functions/":            false,
		"/v1/functions/a/b":         false,
		"/v1/db/rpc/x":              false,
		"/platform/projects/93df6379-8b4c-4056-8e61-647bffd9aa7c/functions/f/test": true,
		"/platform/projects/93df6379-8b4c-4056-8e61-647bffd9aa7c/functions/f":      false,
		"/platform/projects/93df6379-8b4c-4056-8e61-647bffd9aa7c/functions/f/logs": false,
		"/platform/projects/x/data/sql":                                            false,
	} {
		if got := isFunctionInvokePath(p); got != want {
			t.Errorf("%s: got %v, want %v", p, got, want)
		}
	}
}
