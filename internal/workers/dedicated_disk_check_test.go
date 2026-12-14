package workers

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDiskLevelFor(t *testing.T) {
	const gb = int64(1_000_000_000)
	cases := []struct {
		used, vol int64
		want      diskLevel
	}{
		{0, 30 * gb, diskOK},
		{23 * gb, 30 * gb, diskOK},
		{24 * gb, 30 * gb, diskWarn},
		{26 * gb, 30 * gb, diskWarn},
		{27 * gb, 30 * gb, diskCritical},
		{31 * gb, 30 * gb, diskCritical},
		{5 * gb, 0, diskOK}, // unknown volume: never alert
	}
	for _, c := range cases {
		if got := diskLevelFor(c.used, c.vol); got != c.want {
			t.Errorf("diskLevelFor(%d, %d) = %d, want %d", c.used, c.vol, got, c.want)
		}
	}
}

func TestDiskAlerter(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	a := newDiskAlerter()
	a.now = func() time.Time { return now }

	if a.shouldAlert("i1", diskOK) {
		t.Fatal("ok level alerted")
	}
	if !a.shouldAlert("i1", diskWarn) {
		t.Fatal("first warning not alerted")
	}
	if a.shouldAlert("i1", diskWarn) {
		t.Fatal("same level alerted again within a day")
	}
	if !a.shouldAlert("i1", diskCritical) {
		t.Fatal("rise to critical not alerted")
	}
	if a.shouldAlert("i1", diskWarn) {
		t.Fatal("drop from critical to warning alerted")
	}
	now = now.Add(25 * time.Hour)
	if !a.shouldAlert("i1", diskWarn) {
		t.Fatal("level held for a day not re-alerted")
	}
	if a.shouldAlert("i1", diskOK) {
		t.Fatal("ok level alerted")
	}
	if !a.shouldAlert("i1", diskWarn) {
		t.Fatal("rising again after ok not alerted")
	}
	if !a.shouldAlert("i2", diskWarn) {
		t.Fatal("other instance not alerted")
	}
}

func TestRunDiskCheck(t *testing.T) {
	const gb = int64(1_000_000_000)
	usages := []diskUsage{
		{ProjectID: "p1", Slug: "small", Plan: "pro_plus", InstanceID: "i1", UsedBytes: 1 * gb, VolumeBytes: 30 * gb},
		{ProjectID: "p2", Slug: "full", Plan: "pro_plus", InstanceID: "i2", UsedBytes: 25 * gb, VolumeBytes: 30 * gb},
		{ProjectID: "p3", Slug: "fuller", Plan: "team", InstanceID: "i3", UsedBytes: 95 * gb, VolumeBytes: 100 * gb},
	}
	type sent struct {
		title    string
		critical bool
	}
	var got []sent
	alert := func(title, _ string, critical bool) { got = append(got, sent{title, critical}) }
	measure := func(context.Context) ([]diskUsage, error) { return usages, nil }
	a := newDiskAlerter()

	runDiskCheck(context.Background(), measure, a, alert)
	if len(got) != 2 || got[0].critical || !got[1].critical {
		t.Fatalf("alerts = %+v, want a warning for p2 and a critical for p3", got)
	}
	got = nil
	runDiskCheck(context.Background(), measure, a, alert)
	if len(got) != 0 {
		t.Fatalf("second run alerted again: %+v", got)
	}

	failing := func(context.Context) ([]diskUsage, error) { return nil, errors.New("boom") }
	runDiskCheck(context.Background(), failing, a, alert) // must not panic
}
