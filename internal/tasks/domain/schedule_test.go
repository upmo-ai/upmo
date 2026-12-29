package domain

import (
	"errors"
	"testing"
	"time"
)

func mustSchedule(t *testing.T, kind, spec, zone string) Schedule {
	t.Helper()
	s, err := ParseSchedule(kind, spec, zone)
	if err != nil {
		t.Fatalf("ParseSchedule(%q, %q, %q) = %v", kind, spec, zone, err)
	}
	return s
}

func TestScheduleWords(t *testing.T) {
	for _, tc := range []struct{ spec, want string }{
		{"0 9 * * *", "Every day at 09:00"},
		{"30 7 * * *", "Every day at 07:30"},
		{"0 9 * * 1-5", "Every weekday at 09:00"},
		{"0 9 * * 1", "Every Monday at 09:00"},
		{"*/15 * * * *", "Every 15 minutes"},
		{"0 * * * *", "Every hour"},
		{"30 7 1 * *", "Monthly on day 1 at 07:30"},
		{"5 8,20 * * *", "Cron: 5 8,20 * * * (UTC)"},
	} {
		if got := mustSchedule(t, KindCron, tc.spec, "UTC").Words(); got != tc.want {
			t.Errorf("Words(%q) = %q, want %q", tc.spec, got, tc.want)
		}
	}
}

func TestScheduleMinimumInterval(t *testing.T) {
	for _, spec := range []string{"*/14 * * * *", "55,5 * * * *", "0,10 9 * * *", "0,55 0,23 10 6 4", "0 0 30 2 *"} {
		if _, err := ParseSchedule(KindCron, spec, "UTC"); !errors.Is(err, ErrInput) {
			t.Errorf("ParseSchedule(%q) = %v, want ErrInput", spec, err)
		}
	}
	for _, spec := range []string{"*/15 * * * *", "50,5 * * * *", "0,50 0,23 * * 1"} {
		mustSchedule(t, KindCron, spec, "UTC")
	}
}

func TestScheduleRejectsNonFiveFieldCron(t *testing.T) {
	for _, spec := range []string{"@daily", "@every 1h", "0 0 9 * * *", "TZ=UTC 0 9 * * *", "CRON_TZ=UTC 0 9 * * *"} {
		if _, err := ParseSchedule(KindCron, spec, "UTC"); !errors.Is(err, ErrInput) {
			t.Errorf("ParseSchedule(%q) = %v, want ErrInput", spec, err)
		}
	}
}

func TestScheduleSpringGap(t *testing.T) {
	s := mustSchedule(t, KindCron, "30 2 * * *", "America/New_York")
	got, ok := s.Next(time.Date(2026, time.March, 7, 8, 0, 0, 0, time.UTC))
	want := time.Date(2026, time.March, 8, 7, 0, 0, 0, time.UTC)
	if !ok || !got.Equal(want) {
		t.Fatalf("spring Next = %s, %t; want %s, true", got, ok, want)
	}
	next, ok := s.Next(got)
	if !ok || next.Equal(got) {
		t.Fatalf("spring gap repeated: Next(%s) = %s, %t", got, next, ok)
	}
}

func TestScheduleFallRepeat(t *testing.T) {
	s := mustSchedule(t, KindCron, "30 1 * * *", "America/New_York")
	got, ok := s.Next(time.Date(2026, time.October, 31, 8, 0, 0, 0, time.UTC))
	want := time.Date(2026, time.November, 1, 5, 30, 0, 0, time.UTC)
	if !ok || !got.Equal(want) {
		t.Fatalf("fall Next = %s, %t; want %s, true", got, ok, want)
	}
	if got.Equal(time.Date(2026, time.November, 1, 6, 30, 0, 0, time.UTC)) {
		t.Fatal("fall Next selected the repeated EST occurrence")
	}
}

func TestOnceSchedule(t *testing.T) {
	s := mustSchedule(t, KindOnce, "2026-12-30T09:00:00Z", "America/New_York")
	want := time.Date(2026, time.December, 30, 9, 0, 0, 0, time.UTC)
	if !s.Target.Equal(want) || s.Words() != "Once on 2026-12-30 at 04:00 America/New_York" {
		t.Fatalf("once = target:%s words:%q", s.Target, s.Words())
	}
	for _, tc := range []struct{ spec, zone string }{
		{"2026-12-30T09:00:00.9Z", "UTC"},
		{"2026-12-30T09:00:00,9Z", "UTC"},
		{"2026-12-30T9:00:00Z", "UTC"},
		{"0000-01-01T00:00", "Asia/Tokyo"},
		{"0000-01-01T00:00:00+14:00", "UTC"},
	} {
		if _, err := ParseSchedule(KindOnce, tc.spec, tc.zone); !errors.Is(err, ErrInput) {
			t.Fatalf("ParseSchedule(once, %q, %q) = %v, want ErrInput", tc.spec, tc.zone, err)
		}
	}
	gap := mustSchedule(t, KindOnce, "2026-03-08T02:30", "America/New_York")
	if !gap.Target.Equal(time.Date(2026, time.March, 8, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("local once gap = %s", gap.Target)
	}
}
