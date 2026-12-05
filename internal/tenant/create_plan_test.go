package tenant

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// POST /v1/tenants never creates a paid project: Pro and Pro+ go through
// checkout, unknown plans are refused.
func TestCreatePlanAllowed(t *testing.T) {
	for plan, want := range map[string]int{
		"free": 0, "team": 0, "legal_team": 0,
		"pro": http.StatusPaymentRequired, "pro_plus": http.StatusPaymentRequired, "PRO": http.StatusBadRequest,
		"enterprise": http.StatusBadRequest, "x": http.StatusBadRequest,
	} {
		if got, _ := createPlanAllowed(plan); got != want {
			t.Errorf("createPlanAllowed(%q) = %d, want %d", plan, got, want)
		}
	}
}

// CreateProject itself refuses an unpaid Pro+ project, whoever calls it
// (before any database access).
func TestCreateProject_ProPlusNeedsPayment(t *testing.T) {
	svc := &TenantService{}
	_, err := svc.CreateProject(context.Background(), "u", "u@example.test", CreateProjectRequest{Name: "x", Plan: "pro_plus"})
	if !errors.Is(err, ErrCheckoutRequired) {
		t.Fatalf("err = %v, want ErrCheckoutRequired", err)
	}
}
