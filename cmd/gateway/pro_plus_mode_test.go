package main

import "testing"

func TestProPlusCheckoutMode(t *testing.T) {
	for _, tc := range []struct {
		in            string
		on, allowlist bool
	}{
		{"", false, false},
		{"false", false, false},
		{"true", true, false},
		{"TRUE", true, false},
		{"allowlist", true, true},
		{" Allowlist ", true, true},
		{"yes", false, false}, // unknown: off (fail closed)
	} {
		on, allow := proPlusCheckoutMode(tc.in)
		if on != tc.on || allow != tc.allowlist {
			t.Errorf("proPlusCheckoutMode(%q) = %v, %v; want %v, %v", tc.in, on, allow, tc.on, tc.allowlist)
		}
	}
}

func TestProPlusMode_UpgradeFlag(t *testing.T) {
	for _, tc := range []struct {
		in            string
		on, allowlist bool
	}{
		{"", false, false},
		{"true", true, false},
		{"allowlist", true, true},
		{"on", false, false},
	} {
		on, allow := proPlusMode("PRO_PLUS_UPGRADE_ENABLED", tc.in)
		if on != tc.on || allow != tc.allowlist {
			t.Errorf("proPlusMode(%q) = %v, %v; want %v, %v", tc.in, on, allow, tc.on, tc.allowlist)
		}
	}
}
