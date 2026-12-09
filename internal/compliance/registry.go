// Package compliance provides GDPR DPA compliance reporting for Eurobase projects.
package compliance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SubProcessor represents a third-party data processor in the Eurobase stack.
type SubProcessor struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	LegalEntity       string    `json:"legal_entity"`
	Country           string    `json:"country"`
	CountryCode       string    `json:"country_code"`
	Jurisdiction      string    `json:"jurisdiction"`
	Service           string    `json:"service"`
	Purpose           string    `json:"purpose"`
	DataCategories    []string  `json:"data_categories"`
	DataSubjects      string    `json:"data_subjects"`
	TransferMechanism string    `json:"transfer_mechanism"`
	SecurityCerts     []string  `json:"security_certs"`
	DPAUrl            string    `json:"dpa_url,omitempty"`
	PrivacyUrl        string    `json:"privacy_url,omitempty"`
	CloudActRisk      bool      `json:"cloud_act_risk"`
	AddedAt           time.Time `json:"added_at"`
	// WhenEnabled / EnabledBy: set by ListAllSubProcessors only. A
	// provider engaged only for projects that switch on one of
	// EnabledBy (OptInFeatures), never for every project.
	WhenEnabled bool     `json:"when_enabled"`
	EnabledBy   []string `json:"enabled_by,omitempty"`
}

// OptInFeatures are features a project only uses when its developers
// switch them on: social sign-in providers and SMS. Sub-processors linked
// only to these are listed as "when enabled".
var OptInFeatures = []string{
	"oauth_google", "oauth_github", "oauth_apple", "oauth_microsoft", "oauth_linkedin", "sms",
}

// oauthFeatures maps an auth_config oauth_providers key to its feature,
// in a fixed order.
var oauthFeatures = []struct{ provider, feature string }{
	{"google", "oauth_google"},
	{"github", "oauth_github"},
	{"apple", "oauth_apple"},
	{"microsoft", "oauth_microsoft"},
	{"linkedin", "oauth_linkedin"},
}

// ComplianceService provides methods for querying the sub-processor registry
// and generating GDPR compliance reports.
type ComplianceService struct {
	pool      *pgxpool.Pool
	residency ResidencyConfig
}

// ResidencyConfig describes the actual deployment posture that feeds the
// DPA report's `data_flow` section. Closes #173 — until this struct
// existed, `EncryptionAtRest` / `EncryptionInTransit` were hardcoded
// `true` in the report path, which is a truthfulness bug: a dev/staging
// deploy without the TLS floor would still emit a "yes, encrypted in
// transit" claim. Reading this from real startup config means the flag
// answers what the runtime *actually* enforces, not what the design
// document aspires to.
//
// All three fields are populated by env vars on the gateway
// (RESIDENCY_REGION / ENCRYPTION_AT_REST / TLS_MIN). The defaults
// returned by DefaultResidencyConfig() match production today, so an
// operator who forgets to set them gets the truth as-is rather than a
// lie. See docs/compliance/data-residency.md for the chain.
type ResidencyConfig struct {
	// StorageLocation is the human-readable jurisdiction, e.g.
	// "France (Scaleway DC-PAR1 / DC-PAR2)". Drives DPA report's
	// `data_flow.storage_location`.
	StorageLocation string

	// EncryptionAtRest reports whether all customer-data volumes
	// (Postgres RDB, Object Storage, etcd) are encrypted at rest by
	// the underlying provider. On Scaleway this is always true, but
	// the env var lets the runtime *assert* the operator's intent
	// rather than have the report quietly lie.
	EncryptionAtRest bool

	// TLSMin is the floor enforced at the ingress, e.g. "TLS 1.3".
	// Empty string means "operator did not assert" and the report
	// surfaces "unknown" rather than claiming a floor it can't prove.
	TLSMin string
}

// DefaultResidencyConfig returns the production posture (FR + at-rest
// + TLS 1.3). Useful as a fallback so a missing env var gives the
// real shipped configuration, not "unknown" everywhere.
func DefaultResidencyConfig() ResidencyConfig {
	return ResidencyConfig{
		StorageLocation:  "France (Scaleway DC-PAR1 / DC-PAR2)",
		EncryptionAtRest: true,
		TLSMin:           "TLS 1.3",
	}
}

// LoadResidencyConfigFromEnv reads the three #173 env vars and falls
// back to DefaultResidencyConfig() field-by-field for anything unset.
// Field-by-field fallback (instead of "any unset → all defaults") lets
// a dev environment override one knob (e.g. unset TLS_MIN to drop the
// in-transit claim) without losing the others.
//
// Env vars:
//
//	RESIDENCY_REGION      → ResidencyConfig.StorageLocation
//	ENCRYPTION_AT_REST    → ResidencyConfig.EncryptionAtRest
//	                        (any of "1","true","yes","on" → true;
//	                         "0","false","no","off" → false;
//	                         anything else → default true with WARN)
//	TLS_MIN               → ResidencyConfig.TLSMin
//	                        (only "TLS 1.2" / "TLS 1.3" pass through;
//	                         other non-empty values are normalised to
//	                         "" with a WARN so a typo can't emit a
//	                         truthful-shaped lie like
//	                         `encryption_in_transit: true, tls_min: "garbage"`)
//
// Each missing env var is logged at WARN so an auditor can grep the
// startup log and confirm what value was applied (default vs explicit).
func LoadResidencyConfigFromEnv() ResidencyConfig {
	cfg := DefaultResidencyConfig()
	if v := os.Getenv("RESIDENCY_REGION"); v != "" {
		cfg.StorageLocation = v
	} else {
		slog.Warn("residency: RESIDENCY_REGION not set, using default", "default", cfg.StorageLocation)
	}
	if v, ok := os.LookupEnv("ENCRYPTION_AT_REST"); ok {
		parsed, recognised := parseBoolStrict(v)
		if !recognised {
			slog.Warn("residency: ENCRYPTION_AT_REST value unrecognised, using default", "raw", v, "default", cfg.EncryptionAtRest)
		} else {
			cfg.EncryptionAtRest = parsed
		}
	} else {
		slog.Warn("residency: ENCRYPTION_AT_REST not set, using default", "default", cfg.EncryptionAtRest)
	}
	if v, ok := os.LookupEnv("TLS_MIN"); ok {
		cfg.TLSMin = normaliseTLSMin(v)
	} else {
		slog.Warn("residency: TLS_MIN not set, using default", "default", cfg.TLSMin)
	}
	return cfg
}

// allowedTLSMins is the closed set the report can truthfully emit.
// Adding "TLS 1.4" here in the future is the only change needed when
// the standard lands.
var allowedTLSMins = map[string]struct{}{
	"":        {}, // operator explicitly cleared the floor
	"TLS 1.2": {},
	"TLS 1.3": {},
}

// normaliseTLSMin clamps the env-var value to the closed allowlist.
// An unrecognised value becomes "" with a logged warning so the DPA
// report surfaces `encryption_in_transit: false, tls_min: omitted`
// rather than embedding the operator's typo as a truthful-looking
// claim.
func normaliseTLSMin(raw string) string {
	if _, ok := allowedTLSMins[raw]; ok {
		return raw
	}
	slog.Warn("residency: TLS_MIN value not in allowlist, dropping to empty", "raw", raw, "allowed", []string{"", "TLS 1.2", "TLS 1.3"})
	return ""
}

// parseBoolish accepts the common operator-typed booleans without
// surprising case sensitivity. Falls back to dflt for unparseable
// values rather than panicking — a typo'd env var shouldn't take down
// startup. Retained for legacy callers; new callers should prefer
// parseBoolStrict which surfaces "did I recognise this?" so the call
// site can log a warning.
func parseBoolish(v string, dflt bool) bool {
	if got, ok := parseBoolStrict(v); ok {
		return got
	}
	return dflt
}

// parseBoolStrict is parseBoolish with the recognition signal exposed.
// Returns (value, true) for accepted spellings and (false, false) for
// everything else, so a caller can log the typo without burying it.
func parseBoolStrict(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}

// NewComplianceService creates a new ComplianceService backed by the given
// pool. The residency config feeds the DPA report's data-flow section;
// pass DefaultResidencyConfig() if the caller has no config to inject
// (the result is identical to pre-#173 behaviour).
func NewComplianceService(pool *pgxpool.Pool, residency ResidencyConfig) *ComplianceService {
	return &ComplianceService{pool: pool, residency: residency}
}

// ListAllSubProcessors returns all active sub-processors.
func (s *ComplianceService) ListAllSubProcessors(ctx context.Context) ([]SubProcessor, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT sp.id, sp.name, sp.legal_entity, sp.country, sp.country_code, sp.jurisdiction,
		       sp.service, sp.purpose, sp.data_categories, sp.data_subjects,
		       sp.transfer_mechanism, COALESCE(sp.security_certs, '{}'),
		       COALESCE(sp.dpa_url, ''), COALESCE(sp.privacy_url, ''),
		       sp.cloud_act_risk, sp.added_at,
		       COALESCE((SELECT array_agg(DISTINCT sd.eurobase_feature ORDER BY sd.eurobase_feature)
		                   FROM service_dependencies sd WHERE sd.sub_processor_id = sp.id), '{}')
		FROM sub_processors sp
		WHERE sp.active = true
		ORDER BY sp.name, sp.service
	`)
	if err != nil {
		return nil, fmt.Errorf("querying sub_processors: %w", err)
	}
	defer rows.Close()

	var result []SubProcessor
	for rows.Next() {
		var sp SubProcessor
		var features []string
		if err := rows.Scan(
			&sp.ID, &sp.Name, &sp.LegalEntity, &sp.Country, &sp.CountryCode,
			&sp.Jurisdiction, &sp.Service, &sp.Purpose, &sp.DataCategories,
			&sp.DataSubjects, &sp.TransferMechanism, &sp.SecurityCerts,
			&sp.DPAUrl, &sp.PrivacyUrl, &sp.CloudActRisk, &sp.AddedAt, &features,
		); err != nil {
			return nil, fmt.Errorf("scanning sub_processor row: %w", err)
		}
		sp.WhenEnabled, sp.EnabledBy = optInOnly(features)
		result = append(result, sp)
	}
	return result, rows.Err()
}

// optInOnly reports whether every feature a sub-processor serves is an
// opt-in feature (and returns them). A provider with no feature or with
// any always-on feature is not "when enabled".
func optInOnly(features []string) (bool, []string) {
	if len(features) == 0 {
		return false, nil
	}
	for _, f := range features {
		if !slices.Contains(OptInFeatures, f) {
			return false, nil
		}
	}
	return true, features
}

// projectConfig holds the fields we need to determine which features a project uses.
type projectConfig struct {
	ID         string
	Name       string
	Slug       string
	Plan       string
	S3Bucket   string
	AuthConfig json.RawMessage
	Settings   json.RawMessage
}

// getProjectConfig fetches the project configuration needed for feature detection.
func (s *ComplianceService) getProjectConfig(ctx context.Context, projectID string) (*projectConfig, error) {
	var pc projectConfig
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, slug, COALESCE(plan, 'free'),
		       COALESCE(s3_bucket, ''), COALESCE(auth_config, '{}'), COALESCE(settings, '{}')
		FROM projects
		WHERE id = $1
	`, projectID).Scan(&pc.ID, &pc.Name, &pc.Slug, &pc.Plan, &pc.S3Bucket, &pc.AuthConfig, &pc.Settings)
	if err != nil {
		return nil, fmt.Errorf("fetching project %s: %w", projectID, err)
	}
	return &pc, nil
}

// resolveActiveFeatures determines which Eurobase features the project is using.
func (s *ComplianceService) resolveActiveFeatures(ctx context.Context, pc *projectConfig) []string {
	// Always-on features. "support": Eurobase's own mailboxes (support
	// and contact correspondence, which can carry customer data).
	features := []string{"database", "compute", "cache", "support"}

	// Storage: every project gets an S3 bucket, so it's always active.
	if pc.S3Bucket != "" {
		features = append(features, "storage")
	}

	// Email: check if project has email templates configured or auth requires email.
	var emailTemplateCount int
	_ = s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM email_templates WHERE project_id = $1
	`, pc.ID).Scan(&emailTemplateCount)
	if emailTemplateCount > 0 {
		features = append(features, "email")
	} else {
		// Also enable email if auth_config requests email confirmation.
		var authCfg struct {
			RequireEmailConfirmation bool `json:"require_email_confirmation"`
		}
		if json.Unmarshal(pc.AuthConfig, &authCfg) == nil && authCfg.RequireEmailConfirmation {
			features = append(features, "email")
		}
	}

	// Billing: if plan is not free.
	if pc.Plan != "free" {
		features = append(features, "billing")
	}

	// OAuth providers and phone auth.
	var authCfg struct {
		Providers map[string]struct {
			Enabled bool `json:"enabled"`
		} `json:"providers"`
		OAuthProviders map[string]struct {
			Enabled bool `json:"enabled"`
		} `json:"oauth_providers"`
	}
	if json.Unmarshal(pc.AuthConfig, &authCfg) == nil {
		for _, o := range oauthFeatures {
			if p, ok := authCfg.OAuthProviders[o.provider]; ok && p.Enabled {
				features = append(features, o.feature)
			}
		}
		if authCfg.Providers != nil {
			if p, ok := authCfg.Providers["phone"]; ok && p.Enabled {
				features = append(features, "sms")
			}
		}
	}

	return features
}

// GetActiveSubProcessors returns the sub-processors that are active for a specific project,
// based on which features the project has enabled.
func (s *ComplianceService) GetActiveSubProcessors(ctx context.Context, projectID string) ([]SubProcessor, error) {
	pc, err := s.getProjectConfig(ctx, projectID)
	if err != nil {
		return nil, err
	}

	features := s.resolveActiveFeatures(ctx, pc)
	if len(features) == 0 {
		return nil, nil
	}

	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (sp.id)
		       sp.id, sp.name, sp.legal_entity, sp.country, sp.country_code,
		       sp.jurisdiction, sp.service, sp.purpose, sp.data_categories,
		       sp.data_subjects, sp.transfer_mechanism,
		       COALESCE(sp.security_certs, '{}'),
		       COALESCE(sp.dpa_url, ''), COALESCE(sp.privacy_url, ''),
		       sp.cloud_act_risk, sp.added_at
		FROM sub_processors sp
		JOIN service_dependencies sd ON sd.sub_processor_id = sp.id
		WHERE sp.active = true
		  AND sd.eurobase_feature = ANY($1)
		ORDER BY sp.id
	`, features)
	if err != nil {
		return nil, fmt.Errorf("querying active sub_processors: %w", err)
	}
	defer rows.Close()

	var result []SubProcessor
	for rows.Next() {
		var sp SubProcessor
		if err := rows.Scan(
			&sp.ID, &sp.Name, &sp.LegalEntity, &sp.Country, &sp.CountryCode,
			&sp.Jurisdiction, &sp.Service, &sp.Purpose, &sp.DataCategories,
			&sp.DataSubjects, &sp.TransferMechanism, &sp.SecurityCerts,
			&sp.DPAUrl, &sp.PrivacyUrl, &sp.CloudActRisk, &sp.AddedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning active sub_processor row: %w", err)
		}
		result = append(result, sp)
	}
	return result, rows.Err()
}
