package billing

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// An invoice with lines (a Pro+ month and a credit, #685) renders them;
// one without keeps its single line.
func TestRenderInvoicePDF_Lines(t *testing.T) {
	base := InvoiceData{
		InvoiceNumber: "EB-2026-0001", IssuedAt: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
		SellerLegalName: "Eurobase OÜ", BuyerEmail: "buyer@example.com",
		Description: "Eurobase Pro+ subscription — P", AmountCents: 4300, Currency: "EUR",
		PeriodFrom: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), PeriodTo: time.Date(2027, 1, 19, 0, 0, 0, 0, time.UTC),
	}
	single, err := RenderInvoicePDF(base)
	if err != nil {
		t.Fatal(err)
	}
	withLines := base
	withLines.Lines = []InvoiceLine{
		{Description: "Eurobase Pro+ subscription — P", PeriodFrom: base.PeriodFrom, PeriodTo: base.PeriodTo, AmountCents: 5900},
		{Description: "Credit: 20 unused Pro days", AmountCents: -1600},
	}
	multi, err := RenderInvoicePDF(withLines)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(multi, []byte("%PDF-")) || bytes.Equal(single, multi) {
		t.Error("the invoice with lines didn't render differently from the single-line one")
	}
	if got := linePeriod(InvoiceLine{}); got != "" {
		t.Errorf("a line without a period prints %q", got)
	}
	if got := formatEUR(-1600, "EUR"); got != "-€16.00" {
		t.Errorf("credit prints %q", got)
	}
}

// invoiceLines reads an invoice's lines in order; none for an invoice
// without lines (needs a migrated database).
func TestInvoiceLines_DB(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping DB integration test in -short mode")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Skipf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("ping: %v", err)
	}
	unique := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	var userID, projectID, invoiceID, plainID string
	if err := pool.QueryRow(ctx, `INSERT INTO platform_users (email) VALUES ($1) RETURNING id`, "lines-"+unique+"@eurobase.app").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects (owner_id, name, slug, schema_name, s3_bucket, region, plan, status)
		 VALUES ($1, 'Lines', $2, $3, $4, 'fr-par', 'pro', 'active') RETURNING id`,
		userID, "test-lines-"+unique, "tenant_test_lines_"+unique, "eurobase-test-lines-"+unique).Scan(&projectID); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM public.invoices WHERE project_id = $1`, projectID)
		_, _ = pool.Exec(c, `DELETE FROM public.projects WHERE id = $1`, projectID)
		_, _ = pool.Exec(c, `DELETE FROM platform_users WHERE id = $1`, userID)
	})
	for _, id := range []*string{&invoiceID, &plainID} {
		if err := pool.QueryRow(ctx,
			`INSERT INTO public.invoices (project_id, amount_cents, status, billed_to_user_id) VALUES ($1, 4300, 'paid', $2) RETURNING id`,
			projectID, userID).Scan(id); err != nil {
			t.Fatalf("seed invoice: %v", err)
		}
	}
	from := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.invoice_lines (invoice_id, position, description, period_start, period_end, amount_cents)
		 VALUES ($1, 2, 'Credit: 20 unused Pro days', NULL, NULL, -1600),
		        ($1, 1, 'Eurobase Pro+ subscription — Lines', $2, $3, 5900)`,
		invoiceID, from, from.AddDate(0, 1, 0)); err != nil {
		t.Fatalf("seed lines: %v", err)
	}
	svc := &Service{pool: pool, enabled: true}
	lines, err := svc.invoiceLines(ctx, invoiceID)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[0].AmountCents != 5900 || lines[1].AmountCents != -1600 ||
		!lines[0].PeriodFrom.Equal(from) || !lines[1].PeriodFrom.IsZero() {
		t.Errorf("lines = %+v, want the Pro+ month then the credit", lines)
	}
	none, err := svc.invoiceLines(ctx, plainID)
	if err != nil || len(none) != 0 {
		t.Errorf("invoice without lines: %v, %v", none, err)
	}
	// A valid Pro → Pro+ checkout is accepted (the CHECKs don't refuse
	// everything), and a second unfinished one for the project isn't.
	var checkoutID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, credit_cents, credit_days, period_days, price_cents, amount_cents)
		 VALUES ($1, $2, 'pro', 'pro_plus', 1600, 20, 31, 5900, 4300) RETURNING id`, projectID, userID).Scan(&checkoutID); err != nil {
		t.Fatalf("a valid checkout was refused: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, price_cents, amount_cents)
		 VALUES ($1, $2, 'free', 'pro_plus', 5900, 5900)`, projectID, userID); err == nil {
		t.Error("a second unfinished checkout for the project was accepted")
	}
	// A late payment for an expired checkout can be refunded while a new
	// checkout is open.
	if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = 'expired' WHERE id = $1`, checkoutID); err != nil {
		t.Fatal(err)
	}
	var second string
	if err := pool.QueryRow(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, price_cents, amount_cents)
		 VALUES ($1, $2, 'free', 'pro_plus', 5900, 5900) RETURNING id`, projectID, userID).Scan(&second); err != nil {
		t.Fatalf("new checkout after an expired one: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE public.upgrade_checkouts SET state = 'refund_pending' WHERE id = $1`, checkoutID); err != nil {
		t.Errorf("the late-paid expired checkout can't be marked for refund: %v", err)
	}
	// Deleting the project keeps the checkouts as payment records.
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM public.upgrade_checkouts WHERE id = ANY($1)`, []string{checkoutID, second})
	})

	// A credit that isn't whole euros, or an amount that doesn't add up,
	// is refused by the checkout table.
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, credit_cents, price_cents, amount_cents)
		 VALUES ($1, $2, 'pro', 'pro_plus', 1650, 5900, 4250)`, projectID, userID); err == nil {
		t.Error("a credit in cents was accepted")
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, credit_cents, price_cents, amount_cents)
		 VALUES ($1, $2, 'pro', 'pro_plus', 1600, 5900, 4000)`, projectID, userID); err == nil {
		t.Error("an amount that isn't price minus credit was accepted")
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO public.upgrade_checkouts (project_id, owner_id, from_plan, to_plan, credit_cents, price_cents, amount_cents)
		 VALUES ($1, $2, 'free', 'pro_plus', 1600, 5900, 4300)`, projectID, userID); err == nil {
		t.Error("a credit on an upgrade from Free was accepted")
	}
	var canDelete, canChangeLines bool
	if err := pool.QueryRow(ctx, `SELECT has_table_privilege('eurobase_gateway', 'public.upgrade_checkouts', 'DELETE'),
	        has_table_privilege('eurobase_gateway', 'public.invoice_lines', 'UPDATE')
	     OR has_table_privilege('eurobase_gateway', 'public.invoice_lines', 'DELETE')`).Scan(&canDelete, &canChangeLines); err != nil {
		t.Fatal(err)
	}
	if canDelete || canChangeLines {
		t.Errorf("gateway: delete checkouts %v, change invoice lines %v; want neither", canDelete, canChangeLines)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projectID); err != nil {
		t.Fatalf("delete the project: %v", err)
	}
	var kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.upgrade_checkouts WHERE id = ANY($1) AND project_id IS NULL`,
		[]string{checkoutID, second}).Scan(&kept); err != nil || kept != 2 {
		t.Errorf("after the project delete %d of 2 checkouts kept (err %v)", kept, err)
	}
}
