// Package email provides Scaleway TEM integration for transactional email.
package email

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"
)

// defaultMaxBCC is the upper bound on recipients per TEM POST when we
// don't have an explicit override. Closes #35. Scaleway TEM caps
// recipients per message at TemEmailsMaxRecipients (10 on a default
// domain) — and that quota counts the visible To slot too, so we send
// 1 To + at most defaultMaxBCC BCCs per chunk. Operators with a raised
// Scaleway quota set TEM_MAX_RECIPIENTS_PER_MESSAGE to the new limit
// without a deploy.
const defaultMaxBCC = 9

// BulkChunkError records a single per-chunk failure during a bulk send.
// Recipients is the BCC list that didn't go out; Err is the wrapped
// underlying error (typically a TEM API non-2xx response).
type BulkChunkError struct {
	Recipients []string `json:"recipients"`
	Error      string   `json:"error"`
}

// BulkResult is the per-call summary of a chunked bulk send. Sent /
// Failed are recipient counts (not chunk counts) so the UI can surface
// "12 / 15 delivered" directly. Errors lists the chunks that didn't go
// out so an operator can retry just those.
type BulkResult struct {
	Sent   int              `json:"sent"`
	Failed int              `json:"failed"`
	Errors []BulkChunkError `json:"errors,omitempty"`
}

// EmailClient sends transactional emails via the Scaleway TEM REST API.
type EmailClient struct {
	httpClient *http.Client
	authToken  string
	region     string
	projectID  string
	fromEmail  string
	fromName   string
	// replyTo, when set, adds a Reply-To header to every message
	// (WithReplyTo). Only platform mail uses it — never a project's
	// mail to its own app users.
	replyTo string
}

// NewEmailClient creates a new TEM email client.
// If authToken is empty, emails will be logged instead of sent.
func NewEmailClient(authToken, region, projectID, fromEmail, fromName string) *EmailClient {
	if region == "" {
		region = "fr-par"
	}
	if fromName == "" {
		fromName = "Eurobase"
	}
	return &EmailClient{
		httpClient: &http.Client{Timeout: 10 * time.Second},
		authToken:  authToken,
		region:     region,
		projectID:  projectID,
		fromEmail:  fromEmail,
		fromName:   fromName,
	}
}

// Configured returns true if the client has TEM credentials.
func (c *EmailClient) Configured() bool {
	return c.authToken != "" && c.fromEmail != ""
}

// temRequest is the JSON body for the Scaleway TEM send API.
type temRequest struct {
	From    temAddress   `json:"from"`
	To      []temAddress `json:"to"`
	Bcc     []temAddress `json:"bcc,omitempty"`
	Subject string       `json:"subject"`
	// Text is the plain-text alternative (HTMLToText); omitted when
	// the HTML has no text.
	Text      string `json:"text,omitempty"`
	HTML      string `json:"html"`
	ProjectID string `json:"project_id"`
	// AdditionalHeaders are extra message headers (TEM's
	// additional_headers), e.g. List-Unsubscribe on bulk mail.
	AdditionalHeaders []Header `json:"additional_headers,omitempty"`
}

// Header is one extra message header sent through TEM.
type Header struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type temAddress struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// Send sends an email via Scaleway TEM. If unconfigured, it logs instead.
func (c *EmailClient) Send(ctx context.Context, to, subject, htmlBody string) error {
	_, err := c.SendWithID(ctx, to, subject, htmlBody)
	return err
}

// temResponse is the part of TEM's create-email response we keep: the
// email id, which `scw tem email get` and TEM's console look up.
type temResponse struct {
	Emails []struct {
		ID string `json:"id"`
	} `json:"emails"`
}

// WithFrom returns a copy of the client that sends from another address
// (same credentials and project). Empty fromEmail keeps the current one.
func (c *EmailClient) WithFrom(fromEmail, fromName string) *EmailClient {
	cp := *c
	if fromEmail != "" {
		cp.fromEmail = fromEmail
	}
	if fromName != "" {
		cp.fromName = fromName
	}
	return &cp
}

// WithReplyTo returns a copy of the client that adds "Reply-To: addr" to
// every message (unless the message sets its own). Empty addr: none.
func (c *EmailClient) WithReplyTo(addr string) *EmailClient {
	cp := *c
	cp.replyTo = addr
	return &cp
}

// ReplyToFromEnv reads EMAIL_REPLY_TO, the Reply-To of platform mail. A
// value that isn't one plain address is logged and ignored.
func ReplyToFromEnv() string {
	v := strings.TrimSpace(os.Getenv("EMAIL_REPLY_TO"))
	if v == "" {
		return ""
	}
	a, err := mail.ParseAddress(v)
	if err != nil || a.Address != v {
		slog.Error("EMAIL_REPLY_TO is not a plain email address; platform mail goes out without Reply-To", "value", v)
		return ""
	}
	return a.Address
}

// withReplyTo adds the client's Reply-To to headers unless they already
// carry one.
func (c *EmailClient) withReplyTo(headers []Header) []Header {
	if c.replyTo == "" {
		return headers
	}
	for _, h := range headers {
		if strings.EqualFold(h.Key, "Reply-To") {
			return headers
		}
	}
	out := make([]Header, 0, len(headers)+1)
	out = append(out, headers...)
	return append(out, Header{Key: "Reply-To", Value: c.replyTo})
}

// FromEmail is the sender address the client uses.
func (c *EmailClient) FromEmail() string { return c.fromEmail }

// FromName is the sender name the client uses.
func (c *EmailClient) FromName() string { return c.fromName }

// SendWithID is Send, returning TEM's email id ("" when unconfigured or
// when the response carries none).
func (c *EmailClient) SendWithID(ctx context.Context, to, subject, htmlBody string) (string, error) {
	return c.SendWithHeaders(ctx, to, subject, htmlBody, nil)
}

// SendWithHeaders is SendWithID with extra message headers.
func (c *EmailClient) SendWithHeaders(ctx context.Context, to, subject, htmlBody string, headers []Header) (string, error) {
	if !c.Configured() {
		slog.Warn("email not configured, logging instead",
			"to", to,
			"subject", subject,
		)
		slog.Debug("email body (not sent)", "html", htmlBody)
		return "", nil
	}

	payload := temRequest{
		From:      temAddress{Email: c.fromEmail, Name: c.fromName},
		To:        []temAddress{{Email: to}},
		Subject:   subject,
		Text:      HTMLToText(htmlBody),
		HTML:      htmlBody,
		ProjectID: c.projectID,

		AdditionalHeaders: c.withReplyTo(headers),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal email payload: %w", err)
	}

	url := fmt.Sprintf("https://api.scaleway.com/transactional-email/v1alpha1/regions/%s/emails", c.region)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", c.authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		slog.Error("TEM API request failed", "error", err, "to", to, "subject", subject)
		return "", fmt.Errorf("TEM API request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		slog.Error("TEM API error",
			"status", resp.StatusCode,
			"body", string(respBody),
			"to", to,
			"subject", subject,
		)
		return "", &TEMError{Status: resp.StatusCode, Body: string(respBody)}
	}

	var parsed temResponse
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&parsed)
	id := ""
	if len(parsed.Emails) > 0 {
		id = parsed.Emails[0].ID
	}
	slog.Info("email sent", "to", to, "subject", subject, "tem_email_id", id)
	return id, nil
}

// TEMError is a non-2xx answer from the TEM API.
type TEMError struct {
	Status int
	Body   string
}

func (e *TEMError) Error() string {
	return fmt.Sprintf("TEM API returned %d: %s", e.Status, e.Body)
}

// SendBulk sends one HTML email to every recipient via BCC so
// recipients don't see each other's addresses. The visible To is the
// sender itself (configured fromEmail), which is standard for
// announcements.
//
// Closes #35. The recipient list is split into chunks of at most
// maxBCCPerMessage(), one TEM POST per chunk. A chunk that fails
// (network error, TEM 403/429/5xx) is recorded in BulkResult.Errors
// and the loop continues; this matters because the original behaviour
// — a single POST with N recipients — returned 403 from TEM the
// moment N exceeded the per-message quota, dropping the whole send
// even though up to 10 of the addresses would have gone out fine. The
// caller decides how to surface partial success; the wrapping error
// is non-nil only when every chunk failed.
//
// Recipients are sent in the order received; ordering matters for
// audit-trail reproducibility (the first 9 of an alphabetical list
// will land in chunk 1, etc.).
func (c *EmailClient) SendBulk(ctx context.Context, bccRecipients []string, subject, htmlBody string) (BulkResult, error) {
	res := BulkResult{}
	if !c.Configured() {
		return res, fmt.Errorf("email client not configured (TEM credentials missing)")
	}
	if len(bccRecipients) == 0 {
		return res, fmt.Errorf("no recipients")
	}

	chunkSize := maxBCCPerMessage()
	chunks := chunkRecipients(bccRecipients, chunkSize)

	// Split-and-retry per chunk. If a chunk fails (Scaleway TEM is
	// all-or-nothing per POST — one bad recipient rejects the whole
	// batch), sendChunkWithRetry recurses on halves down to size 1
	// so one bad address only loses itself, not the other 9 real
	// customers who shared the chunk. Reserved-TLD probes on the
	// audience side (tenant/broadcast_admin_handlers.go) are the
	// primary defense; this is the belt for any format-invalid
	// address that slips past — e.g. a manually-inserted allowlist
	// row with a typo.
	for i, chunk := range chunks {
		before := res.Sent + res.Failed
		c.sendChunkWithRetry(ctx, chunk, subject, htmlBody, &res)
		after := res.Sent + res.Failed
		slog.Debug("bulk email chunk done",
			"chunk_index", i,
			"chunk_size", len(chunk),
			"total_chunks", len(chunks),
			"processed", after-before,
		)
	}

	slog.Info("bulk email completed",
		"sent", res.Sent,
		"failed", res.Failed,
		"chunks", len(chunks),
		"subject", subject,
	)

	if res.Sent == 0 {
		return res, fmt.Errorf("every chunk failed: %d recipients, %d errors", len(bccRecipients), len(res.Errors))
	}
	return res, nil
}

// sendChunkWithRetry attempts a single TEM POST for `chunk`; on
// failure, splits into halves and recurses so the search converges
// on the specific bad address(es).
//
// Complexity: O(chunk_size) API calls in the pathological case
// (every address bad), O(log chunk_size) when 0 or 1 are bad — which
// is the realistic case. Cheap by construction; TEM's per-call
// overhead is small compared to the alternative of losing a whole
// chunk to one typo.
//
// Design decision: split on ANY failure (not just format errors).
// If the underlying issue is a 5xx / network blip, the singletons
// all fail too and get recorded individually — the operator sees
// exactly which addresses didn't go out. If we gated on error
// class we'd need to parse TEM's error format, which is fragile
// (Scaleway can change the wording without notice). Amplification
// risk on a 429 is bounded because the outer for-loop is sequential
// and each singleton retry only re-hits TEM once.
//
// Successful sends append to res.Sent; each failed singleton
// appends to res.Failed + res.Errors so the operator sees the
// specific bad address in the console, not a batch of 10.
func (c *EmailClient) sendChunkWithRetry(ctx context.Context, chunk []string, subject, htmlBody string, res *BulkResult) {
	if len(chunk) == 0 {
		return
	}
	if err := c.sendBulkChunk(ctx, chunk, subject, htmlBody); err == nil {
		res.Sent += len(chunk)
		return
	} else if len(chunk) == 1 {
		// Bottom of the recursion — this specific address is bad.
		// Log at Warn (individual bad address = normal) rather than
		// Error (would flood logs during a batch of typos).
		slog.Warn("bulk email: recipient failed after isolation",
			"recipient", chunk[0],
			"error", err,
			"subject", subject,
		)
		res.Failed++
		res.Errors = append(res.Errors, BulkChunkError{
			Recipients: chunk,
			Error:      err.Error(),
		})
		return
	} else {
		slog.Info("bulk email chunk failed, splitting to isolate bad recipient(s)",
			"chunk_size", len(chunk),
			"error", err,
			"subject", subject,
		)
	}
	mid := len(chunk) / 2
	c.sendChunkWithRetry(ctx, chunk[:mid], subject, htmlBody, res)
	c.sendChunkWithRetry(ctx, chunk[mid:], subject, htmlBody, res)
}

// sendBulkChunk issues one TEM POST for a single chunk of recipients.
// The chunk size is bounded by the caller (SendBulk) to fit the
// TemEmailsMaxRecipients quota; this function only does the HTTP.
func (c *EmailClient) sendBulkChunk(ctx context.Context, bccRecipients []string, subject, htmlBody string) error {
	bcc := make([]temAddress, 0, len(bccRecipients))
	for _, r := range bccRecipients {
		bcc = append(bcc, temAddress{Email: r})
	}

	payload := temRequest{
		From:      temAddress{Email: c.fromEmail, Name: c.fromName},
		To:        []temAddress{{Email: c.fromEmail, Name: c.fromName}},
		Bcc:       bcc,
		Subject:   subject,
		Text:      HTMLToText(htmlBody),
		HTML:      htmlBody,
		ProjectID: c.projectID,

		AdditionalHeaders: c.withReplyTo(nil),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal bulk email: %w", err)
	}

	url := fmt.Sprintf("https://api.scaleway.com/transactional-email/v1alpha1/regions/%s/emails", c.region)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", c.authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("TEM bulk request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("TEM API returned %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}

// chunkRecipients splits the recipient list into contiguous chunks of
// at most size. Stable order: chunk[0] is recipients[0:size], chunk[1]
// is recipients[size:2*size], etc. Empty input returns an empty
// slice; size<=0 falls back to defaultMaxBCC so a misconfigured env
// override can't disable batching entirely.
func chunkRecipients(recipients []string, size int) [][]string {
	if size <= 0 {
		size = defaultMaxBCC
	}
	if len(recipients) == 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(recipients)+size-1)/size)
	for i := 0; i < len(recipients); i += size {
		end := i + size
		if end > len(recipients) {
			end = len(recipients)
		}
		chunks = append(chunks, recipients[i:end])
	}
	return chunks
}

// maxBCCPerMessage returns the per-TEM-POST BCC cap. Reads the
// TEM_MAX_RECIPIENTS_PER_MESSAGE env var and falls back to
// defaultMaxBCC (9) on missing/invalid values. Operators with a
// raised Scaleway quota flip this env var; no deploy needed.
func maxBCCPerMessage() int {
	if raw := os.Getenv("TEM_MAX_RECIPIENTS_PER_MESSAGE"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
		slog.Warn("ignoring invalid TEM_MAX_RECIPIENTS_PER_MESSAGE", "value", raw)
	}
	return defaultMaxBCC
}
