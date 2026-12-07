package email

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	"github.com/eurobase/euroback/internal/vault"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A sender that was never verified must still reach the test send with
// its saved password: the test is what verifies it. The regular send
// path keeps refusing it.
func TestSenderLoad_TestSendGetsPassword(t *testing.T) {
	adminURL := os.Getenv("EMAIL_LOG_TEST_ADMIN_URL")
	if adminURL == "" {
		t.Skip("EMAIL_LOG_TEST_ADMIN_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	vs, err := vault.NewVaultService(pool, base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	svc := NewSenderService(pool, vs)

	b := make([]byte, 6)
	_, _ = rand.Read(b)
	suffix := hex.EncodeToString(b)
	projectID := "5e1a0c9d-0000-4000-8002-" + suffix
	if _, err := pool.Exec(ctx, `INSERT INTO platform_users (id, email) VALUES ($1, $2)`, projectID, "smtp-"+suffix+"@test.local"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		VALUES ($1, $1, 'smtp-test', $2, $3, $4, 'fr-par', 'pro', 'active')`,
		projectID, "smtp-"+suffix, "tenant_smtp_"+suffix, "b-smtp-"+suffix); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM project_email_senders WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projectID)
		_, _ = pool.Exec(ctx, `DELETE FROM platform_users WHERE id = $1`, projectID)
	})

	req := UpsertRequest{
		Host: "smtp.example.net", Port: 465, Encryption: EncryptionTLS,
		Username: "resend", Password: "s3cret-pw", FromEmail: "noreply@example.net",
	}
	if _, err := svc.Upsert(ctx, projectID, req); err != nil {
		t.Fatal(err)
	}

	sender, err := svc.loadForTest(ctx, projectID)
	if err != nil {
		t.Fatalf("loadForTest: %v", err)
	}
	if sender.Username != "resend" || sender.Password != "s3cret-pw" {
		t.Fatalf("test send got username %q, password set %v; want the saved login", sender.Username, sender.Password != "")
	}
	if err := senderUsable(sender); err != nil {
		t.Errorf("senderUsable: %v", err)
	}

	if _, err := svc.LoadForSend(ctx, projectID); !errors.Is(err, ErrSenderNotVerified) {
		t.Errorf("LoadForSend on an unverified sender: err = %v, want ErrSenderNotVerified", err)
	}

	// Saved again without a password (same server and account): the
	// stored one is kept and still reaches the test send.
	req.Password = ""
	if _, err := svc.Upsert(ctx, projectID, req); err != nil {
		t.Fatal(err)
	}
	if sender, err := svc.loadForTest(ctx, projectID); err != nil {
		t.Errorf("after save without password: %v", err)
	} else if sender.Password != "s3cret-pw" {
		t.Errorf("after save without password: password not kept (set: %v)", sender.Password != "")
	}

	// A save that changes the host between the password check and the
	// write (another admin) must not leave the stored password under the
	// new host: this save is refused and the other one stands.
	upsertAfterPasswordCheck = func() {
		if _, err := pool.Exec(ctx, `UPDATE project_email_senders SET host = 'other.example.net' WHERE project_id = $1`, projectID); err != nil {
			t.Error(err)
		}
	}
	_, err = svc.Upsert(ctx, projectID, req)
	upsertAfterPasswordCheck = nil
	if err == nil {
		t.Fatal("save without password raced with a host change: want an error")
	}
	var host string
	if err := pool.QueryRow(ctx, `SELECT host FROM project_email_senders WHERE project_id = $1`, projectID).Scan(&host); err != nil || host != "other.example.net" {
		t.Errorf("host after the refused save = %q (err %v), want the other save's", host, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE project_email_senders SET host = 'smtp.example.net' WHERE project_id = $1`, projectID); err != nil {
		t.Fatal(err)
	}

	if err := svc.MarkVerified(ctx, projectID); err != nil {
		t.Fatal(err)
	}
	if sender, err := svc.LoadForSend(ctx, projectID); err != nil || sender.Password != "s3cret-pw" {
		t.Errorf("LoadForSend after verify: err=%v", err)
	}
}
