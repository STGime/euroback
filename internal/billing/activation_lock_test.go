package billing

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// One activation per pending project at a time: a second delivery while
// the first holds the lock gets locked=false; after the first releases
// it, the lock is free again. Another pending project isn't affected.
func TestLockPendingActivation(t *testing.T) {
	pool := handoverTestDB(t)
	ctx := context.Background()
	svc := NewService(pool, nil, Config{}, true)
	id := fmt.Sprintf("pending-%d", time.Now().UnixNano())

	unlock, locked, err := svc.lockPendingActivation(ctx, id)
	if err != nil || !locked {
		t.Fatalf("first lock: locked=%v err=%v", locked, err)
	}
	if _, again, err := svc.lockPendingActivation(ctx, id); err != nil || again {
		t.Fatalf("second delivery while held: locked=%v err=%v, want false", again, err)
	}
	unlockOther, other, err := svc.lockPendingActivation(ctx, id+"-other")
	if err != nil || !other {
		t.Fatalf("another pending project: locked=%v err=%v, want true", other, err)
	}
	unlockOther()
	unlock()
	unlock2, locked2, err := svc.lockPendingActivation(ctx, id)
	if err != nil || !locked2 {
		t.Fatalf("after release: locked=%v err=%v, want true", locked2, err)
	}
	unlock2()
}

func TestPlanDisplayName(t *testing.T) {
	for code, want := range map[string]string{"pro": "Pro", "team": "Team", "legal_team": "Legal Team", "free": "Free", "x": "x"} {
		if got := PlanDisplayName(code); got != want {
			t.Errorf("PlanDisplayName(%q) = %q, want %q", code, got, want)
		}
	}
}
