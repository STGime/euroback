// Package customdomain manages per-project custom hostnames (#15): a
// project can attach its own domain (api.customer.com) alongside its
// <slug>.eurobase.app subdomain. This package is the control plane —
// register, verify (DNS TXT ownership proof), list, delete. Routing a
// verified host to its project and per-domain TLS are separate concerns
// (follow-up PRs); nothing here serves traffic.
package customdomain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// challengePrefix is prepended to the hostname for the TXT ownership
// record: a project proves control of api.customer.com by setting
// _eurobase-challenge.api.customer.com = <verification_token>.
const challengePrefix = "_eurobase-challenge."

// reservedSuffix is Eurobase's own domain; a project can't register a
// hostname under it as a "custom" domain (those are slug subdomains).
const reservedSuffix = ".eurobase.app"

var (
	// ErrInvalidHostname is returned for a malformed or disallowed hostname.
	ErrInvalidHostname = errors.New("invalid hostname")
	// ErrHostnameTaken is returned when the hostname is already registered
	// (to this or another project).
	ErrHostnameTaken = errors.New("hostname already registered")
	// ErrNotFound is returned when a domain row doesn't exist for the project.
	ErrNotFound = errors.New("domain not found")
	// ErrDNSUnavailable is returned when the DNS lookup itself failed
	// (resolver down / timeout / SERVFAIL) — distinct from "the record
	// isn't there yet". The caller should surface a retryable 503 and
	// leave the domain's status unchanged.
	ErrDNSUnavailable = errors.New("dns lookup unavailable")
)

// hostnameRe matches a conservative DNS hostname: lowercase letters,
// digits and hyphens per label, labels joined by dots, at least two
// labels. Labels may not start/end with a hyphen. (Length is checked
// separately.)
var hostnameRe = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Resolver is the DNS lookup surface the verifier needs. Injectable so
// verification is unit-testable without real DNS.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// Domain is a project's custom-domain row. VerificationToken and the DNS
// instructions are only meaningful while the domain is unverified.
type Domain struct {
	ID         string     `json:"id"`
	Hostname   string     `json:"hostname"`
	Status     string     `json:"status"` // pending | verified | failed
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	// VerificationToken is the raw TXT value; surfaced to the client via
	// ChallengeValue, not as its own JSON field.
	VerificationToken string `json:"-"`
	// DNS record the project must set to prove ownership.
	ChallengeRecord string `json:"challenge_record,omitempty"` // _eurobase-challenge.<hostname>
	ChallengeValue  string `json:"challenge_value,omitempty"`  // the TXT value
}

// Service is the custom-domain control plane.
type Service struct {
	pool     *pgxpool.Pool
	resolver Resolver
}

// NewService builds a Service with a default DNS resolver (a 5 s timeout
// per lookup).
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, resolver: timeoutResolver{d: 5 * time.Second}}
}

// WithResolver overrides the DNS resolver (tests).
func (s *Service) WithResolver(r Resolver) *Service { s.resolver = r; return s }

// normalizeHostname lowercases, trims, and strips a trailing dot and a
// leading scheme/"@" a user might paste. Returns the cleaned hostname.
func normalizeHostname(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	h = strings.TrimPrefix(h, "@")
	h = strings.Trim(h, ".")
	if i := strings.IndexByte(h, '/'); i >= 0 {
		h = h[:i]
	}
	return h
}

// validateHostname returns the cleaned hostname or an error. It rejects
// anything that isn't a plausible registrable hostname, and any name
// under eurobase.app (those are slug subdomains, not custom domains).
func validateHostname(raw string) (string, error) {
	h := normalizeHostname(raw)
	if h == "" || len(h) > 253 {
		return "", fmt.Errorf("%w: give a hostname like api.example.com", ErrInvalidHostname)
	}
	if !hostnameRe.MatchString(h) {
		return "", fmt.Errorf("%w: %q is not a valid hostname", ErrInvalidHostname, h)
	}
	if h == "eurobase.app" || strings.HasSuffix(h, reservedSuffix) {
		return "", fmt.Errorf("%w: eurobase.app hostnames are managed for you", ErrInvalidHostname)
	}
	return h, nil
}

// verificationMatches reports whether any TXT record equals the token.
// Pure, so the match rule is unit-testable on its own.
func verificationMatches(records []string, token string) bool {
	if token == "" {
		return false
	}
	for _, r := range records {
		if strings.TrimSpace(r) == token {
			return true
		}
	}
	return false
}

func newToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "eb_verify_" + hex.EncodeToString(b), nil
}

func challengeRecord(hostname string) string { return challengePrefix + hostname }

// withInstructions fills the DNS-instruction fields (only useful while
// unverified).
func (d *Domain) withInstructions() *Domain {
	d.ChallengeRecord = challengeRecord(d.Hostname)
	d.ChallengeValue = d.VerificationToken
	return d
}

// Register validates and stores a new pending custom domain for the
// project, returning the row with DNS instructions. Fails if the
// hostname is already registered anywhere.
func (s *Service) Register(ctx context.Context, projectID, rawHostname string) (*Domain, error) {
	hostname, err := validateHostname(rawHostname)
	if err != nil {
		return nil, err
	}
	token, err := newToken()
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}

	var d Domain
	err = s.pool.QueryRow(ctx,
		`INSERT INTO public.project_domains (project_id, hostname, verification_token)
		 VALUES ($1, $2, $3)
		 RETURNING id, hostname, status, verified_at, created_at`,
		projectID, hostname, token,
	).Scan(&d.ID, &d.Hostname, &d.Status, &d.VerifiedAt, &d.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrHostnameTaken
		}
		return nil, fmt.Errorf("insert domain: %w", err)
	}
	d.VerificationToken = token
	return d.withInstructions(), nil
}

// List returns the project's custom domains, newest first.
func (s *Service) List(ctx context.Context, projectID string) ([]Domain, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, hostname, status, verification_token, verified_at, created_at
		   FROM public.project_domains
		  WHERE project_id = $1
		  ORDER BY created_at DESC`,
		projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	defer rows.Close()

	out := make([]Domain, 0)
	for rows.Next() {
		var d Domain
		var tok string
		if err := rows.Scan(&d.ID, &d.Hostname, &d.Status, &tok, &d.VerifiedAt, &d.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan domain: %w", err)
		}
		d.VerificationToken = tok
		if d.Status != "verified" {
			d.withInstructions()
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// load reads one domain row scoped to the project, filling the DNS
// instruction fields for a not-yet-verified domain.
func (s *Service) load(ctx context.Context, projectID, id string) (*Domain, error) {
	var d Domain
	var tok string
	err := s.pool.QueryRow(ctx,
		`SELECT id, hostname, status, verification_token, verified_at, created_at
		   FROM public.project_domains WHERE id = $1 AND project_id = $2`,
		id, projectID,
	).Scan(&d.ID, &d.Hostname, &d.Status, &tok, &d.VerifiedAt, &d.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("load domain: %w", err)
	}
	d.VerificationToken = tok
	if d.Status != "verified" {
		d.withInstructions()
	}
	return &d, nil
}

// Delete removes a domain by id, scoped to the project, and returns the
// removed hostname (for the audit log).
func (s *Service) Delete(ctx context.Context, projectID, id string) (string, error) {
	var hostname string
	err := s.pool.QueryRow(ctx,
		`DELETE FROM public.project_domains
		  WHERE id = $1 AND project_id = $2
		  RETURNING hostname`,
		id, projectID,
	).Scan(&hostname)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("delete domain: %w", err)
	}
	return hostname, nil
}

// Verify checks the TXT ownership record and, for a not-yet-verified
// domain, promotes it to verified (or marks it failed when the record
// isn't present/matching yet). An already-verified domain is returned
// unchanged: the TXT proof is one-time, so removing the record later — or
// re-running Verify — must never demote a live domain. A DNS lookup that
// fails for any reason other than "no such record" (resolver down,
// timeout, SERVFAIL) returns ErrDNSUnavailable and leaves status as-is.
func (s *Service) Verify(ctx context.Context, projectID, id string) (*Domain, error) {
	d, err := s.load(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if d.Status == "verified" {
		return d, nil
	}
	tok := d.VerificationToken

	records, lookupErr := s.resolver.LookupTXT(ctx, challengeRecord(d.Hostname))
	if lookupErr != nil && !isDNSNotFound(lookupErr) {
		return nil, fmt.Errorf("%w: %v", ErrDNSUnavailable, lookupErr)
	}
	verified := lookupErr == nil && verificationMatches(records, tok)

	newStatus := "failed"
	if verified {
		newStatus = "verified"
	}
	var out Domain
	// `AND status <> 'verified'` guards against a concurrent Verify that
	// promoted the row between load and here — never demote a verified one.
	err = s.pool.QueryRow(ctx,
		`UPDATE public.project_domains
		    SET status = $1,
		        verified_at = CASE WHEN $1 = 'verified' THEN now() ELSE verified_at END,
		        updated_at = now()
		  WHERE id = $2 AND project_id = $3 AND status <> 'verified'
		  RETURNING id, hostname, status, verified_at, created_at`,
		newStatus, id, projectID,
	).Scan(&out.ID, &out.Hostname, &out.Status, &out.VerifiedAt, &out.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Concurrently verified — return the current (verified) row.
			return s.load(ctx, projectID, id)
		}
		return nil, fmt.Errorf("update domain status: %w", err)
	}
	out.VerificationToken = tok
	if out.Status != "verified" {
		out.withInstructions()
	}
	return &out, nil
}

// timeoutResolver wraps net.Resolver with a per-lookup timeout.
type timeoutResolver struct{ d time.Duration }

func (t timeoutResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, t.d)
	defer cancel()
	return (&net.Resolver{}).LookupTXT(ctx, name)
}

// isDNSNotFound reports whether err is a "no such host / no record" DNS
// answer (NXDOMAIN or empty), as opposed to a resolver failure.
func isDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
