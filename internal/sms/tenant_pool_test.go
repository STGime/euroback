package sms

import (
	"context"
	"testing"

	"github.com/eurobase/euroback/internal/query"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A project with a database of its own: the request carries that
// database's pool (sdkTenantPoolMw), and phone codes are stored and
// checked there, never on the shared cluster.
func TestTenantPool_FollowsRequest(t *testing.T) {
	shared, err := pgxpool.New(context.Background(), "postgres://shared@127.0.0.1:1/x")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	own, err := pgxpool.New(context.Background(), "postgres://own@127.0.0.1:1/y")
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()

	s := NewService(nil, shared)
	if got := s.tenantPool(context.Background()); got != shared {
		t.Fatal("without a pool on the request: want the shared pool")
	}
	if got := s.tenantPool(query.ContextWithTenantPool(context.Background(), own)); got != own {
		t.Fatal("with the project's pool on the request: want that pool")
	}
}
