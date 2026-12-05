package compliance

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// DPAReport is the full GDPR Data Processing Agreement compliance report
// for a specific Eurobase project.
type DPAReport struct {
	GeneratedAt          time.Time            `json:"generated_at"`
	Version              string               `json:"version"`
	EurobaseEntity       EntityInfo           `json:"eurobase_entity"`
	Customer             CustomerInfo         `json:"customer"`
	SubProcessors        []SubProcessor       `json:"sub_processors"`
	DataFlow             DataFlowInfo         `json:"data_flow"`
	ProcessingActivities []ProcessingActivity `json:"processing_activities"`
	Summary              ReportSummary        `json:"summary"`
}

// EntityInfo describes the Eurobase legal entity.
type EntityInfo struct {
	Name     string `json:"name"`
	Country  string `json:"country"`
	DPOEmail string `json:"dpo_email"`
}

// CustomerInfo describes the customer project context.
type CustomerInfo struct {
	ProjectName string `json:"project_name"`
	ProjectSlug string `json:"project_slug"`
	Plan        string `json:"plan"`
}

// DataFlowInfo describes how data flows through the Eurobase infrastructure.
//
// The three "is encryption real?" flags are read from runtime config
// (ResidencyConfig) rather than hardcoded — closes #173. TLSMin is the
// floor the ingress controller actually enforces, e.g. "TLS 1.3"; an
// empty string means "the runtime can't prove it", in which case
// EncryptionInTransit is reported as `false` rather than aspirationally
// `true`.
type DataFlowInfo struct {
	StorageLocation      string `json:"storage_location"`
	EncryptionAtRest     bool   `json:"encryption_at_rest"`
	EncryptionInTransit  bool   `json:"encryption_in_transit"`
	TLSMin               string `json:"tls_min,omitempty"`
	CrossBorderTransfers bool   `json:"cross_border_transfers"`
	CrossBorderDetails   string `json:"cross_border_details,omitempty"`
}

// ProcessingActivity describes a single GDPR Article 30 processing activity.
type ProcessingActivity struct {
	Activity       string   `json:"activity"`
	LegalBasis     string   `json:"legal_basis"`
	DataCategories []string `json:"data_categories"`
	Retention      string   `json:"retention"`
}

// ReportSummary provides a high-level overview of the compliance posture.
type ReportSummary struct {
	TotalSubProcessors int    `json:"total_sub_processors"`
	EUOnly             bool   `json:"eu_only"`
	CloudActExposure   bool   `json:"cloud_act_exposure"`
	CloudActDetails    string `json:"cloud_act_details,omitempty"`
}

// GenerateReport builds a full DPA compliance report for the given project.
func (s *ComplianceService) GenerateReport(ctx context.Context, projectID string) (*DPAReport, error) {
	// 1. Get project config.
	pc, err := s.getProjectConfig(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// 2. Resolve active features.
	features := s.resolveActiveFeatures(ctx, pc)

	// 3. Get active sub-processors.
	processors, err := s.GetActiveSubProcessors(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// 4. Build data flow info.
	hasCrossBorder := false
	var crossBorderProviders []string
	for _, sp := range processors {
		if sp.Jurisdiction != "EU" {
			hasCrossBorder = true
			crossBorderProviders = append(crossBorderProviders, fmt.Sprintf("%s (%s — %s)", sp.Name, sp.Country, sp.TransferMechanism))
		}
	}

	// Read encryption + residency posture from runtime config (#173).
	// The previous code hardcoded `true` for both encryption flags,
	// which made the DPA report a polite fiction in any deployment
	// without the TLS floor / encrypted volumes (dev, staging,
	// future-self-hosted). Now an operator-set ENCRYPTION_AT_REST=false
	// or an absent TLS_MIN will surface in the report, not be silently
	// papered over. The whole DataFlowInfo build sits behind
	// BuildDataFlowInfo so a unit test can exercise the truthfulness
	// wire-up without needing a live DB.
	dataFlow := BuildDataFlowInfo(s.residency, hasCrossBorder)
	if hasCrossBorder {
		dataFlow.CrossBorderDetails = "Cross-border transfers occur for optional OAuth providers only: " + strings.Join(crossBorderProviders, "; ")
	}

	// 5. Build processing activities based on enabled features.
	featureSet := make(map[string]bool, len(features))
	for _, f := range features {
		featureSet[f] = true
	}
	logRetentionDays, err := s.requestLogRetentionDays(ctx, pc.Plan)
	if err != nil {
		return nil, err
	}
	activities := buildProcessingActivities(featureSet, logRetentionDays)

	// 6. Calculate summary.
	euOnly := !hasCrossBorder
	cloudActExposure := false
	var cloudActProviders []string
	for _, sp := range processors {
		if sp.CloudActRisk {
			cloudActExposure = true
			cloudActProviders = append(cloudActProviders, sp.Name)
		}
	}

	summary := ReportSummary{
		TotalSubProcessors: len(processors),
		EUOnly:             euOnly,
		CloudActExposure:   cloudActExposure,
	}
	if cloudActExposure {
		summary.CloudActDetails = fmt.Sprintf(
			"The following sub-processors are subject to the US CLOUD Act: %s. "+
				"These are only active because the project has enabled OAuth sign-in with US providers. "+
				"Disabling these OAuth providers will remove all CLOUD Act exposure.",
			strings.Join(cloudActProviders, ", "),
		)
	}

	report := &DPAReport{
		GeneratedAt: time.Now().UTC(),
		Version:     "1.0",
		EurobaseEntity: EntityInfo{
			Name:     "Eurobase",
			Country:  "EU",
			DPOEmail: "dpo@eurobase.app",
		},
		Customer: CustomerInfo{
			ProjectName: pc.Name,
			ProjectSlug: pc.Slug,
			Plan:        pc.Plan,
		},
		SubProcessors:        processors,
		DataFlow:             dataFlow,
		ProcessingActivities: activities,
		Summary:              summary,
	}

	return report, nil
}

// BuildDataFlowInfo composes the report's data_flow section from the
// runtime ResidencyConfig + a cross-border-transfer signal. Pulled out
// of GenerateReport so the #173 truthfulness invariant
// (encryption_in_transit ⇔ TLSMin populated) can be exercised end-to-end
// without a database — see report_test.go::TestBuildDataFlowInfo_Truthful.
//
// The crossBorder flag is computed by the caller from the active
// sub-processor list (any non-EU processor = true). Passing it in
// rather than recomputing keeps this function pure.
func BuildDataFlowInfo(residency ResidencyConfig, crossBorder bool) DataFlowInfo {
	return DataFlowInfo{
		StorageLocation:      residency.StorageLocation,
		EncryptionAtRest:     residency.EncryptionAtRest,
		EncryptionInTransit:  residency.TLSMin != "",
		TLSMin:               residency.TLSMin,
		CrossBorderTransfers: crossBorder,
	}
}

// requestLogRetentionDays is how long request logs are kept for the plan:
// plan_limits.log_retention_days, the value the log cleanup uses
// (gateway/logging.go). It fails when the value can't be read: the report
// must not understate how long logs are kept.
func (s *ComplianceService) requestLogRetentionDays(ctx context.Context, plan string) (int, error) {
	if s.pool == nil {
		return 1, nil
	}
	var days int
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(log_retention_days, 1) FROM public.plan_limits WHERE plan = $1`, plan,
	).Scan(&days); err != nil {
		return 0, fmt.Errorf("read request log retention for plan %q: %w", plan, err)
	}
	return days, nil
}

// buildProcessingActivities returns the standard set of GDPR Article 30
// processing activities, filtered to only those relevant for the project.
func buildProcessingActivities(features map[string]bool, logRetentionDays int) []ProcessingActivity {
	var activities []ProcessingActivity

	// User authentication — always present (database is always on).
	activities = append(activities, ProcessingActivity{
		Activity:       "User authentication",
		LegalBasis:     "Art. 6(1)(b) — performance of contract",
		DataCategories: []string{"email", "password_hash", "session_tokens"},
		Retention:      "Account lifetime",
	})

	// Data storage — always present.
	activities = append(activities, ProcessingActivity{
		Activity:       "Data storage",
		LegalBasis:     "Art. 6(1)(b) — performance of contract",
		DataCategories: []string{"application_data"},
		Retention:      "Customer-defined retention",
	})

	// File storage.
	if features["storage"] {
		activities = append(activities, ProcessingActivity{
			Activity:       "File storage",
			LegalBasis:     "Art. 6(1)(b) — performance of contract",
			DataCategories: []string{"files", "metadata"},
			Retention:      "Until deletion",
		})
	}

	// Email delivery.
	if features["email"] {
		activities = append(activities, ProcessingActivity{
			Activity:       "Email delivery",
			LegalBasis:     "Art. 6(1)(b) — performance of contract",
			DataCategories: []string{"email_addresses", "email_content"},
			Retention:      "30 days",
		})
	}

	// Request logging — always present (compute is always on).
	logRetention := "1 day"
	if logRetentionDays > 1 {
		logRetention = fmt.Sprintf("%d days", logRetentionDays)
	}
	activities = append(activities, ProcessingActivity{
		Activity:       "Request logging",
		LegalBasis:     "Art. 6(1)(f) — legitimate interest",
		DataCategories: []string{"ip_addresses", "user_agent", "request_path"},
		Retention:      logRetention,
	})

	// Payment processing.
	if features["billing"] {
		activities = append(activities, ProcessingActivity{
			Activity:       "Payment processing",
			LegalBasis:     "Art. 6(1)(b) — performance of contract",
			DataCategories: []string{"payment_data"},
			Retention:      "Legal requirement (7 years)",
		})
	}

	return activities
}
