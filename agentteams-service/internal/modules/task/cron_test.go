package task

import (
	"testing"
	"time"
)

func mustCron(t *testing.T, expr string) *CronSpec {
	t.Helper()
	c, err := ParseCron(expr)
	if err != nil {
		t.Fatalf("ParseCron(%q): %v", expr, err)
	}
	return c
}

func TestCronNext(t *testing.T) {
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		expr string
		want time.Time
	}{
		{"*/5 * * * *", time.Date(2026, 11, 14, 10, 5, 0, 0, time.UTC)},
		{"30 9 * * *", time.Date(2026, 11, 15, 9, 30, 0, 0, time.UTC)},
		{"0 0 1 * *", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{"0 12 * * 1", time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)},
		{"15,45 * * * *", time.Date(2026, 11, 14, 10, 15, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		got, ok := mustCron(t, tc.expr).Next(base)
		if !ok || !got.Equal(tc.want) {
			t.Errorf("%q Next = %v ok=%v, want %v", tc.expr, got, ok, tc.want)
		}
	}
}

func TestCronNextStrictlyAfter(t *testing.T) {
	c := mustCron(t, "*/5 * * * *")
	base := time.Date(2026, 11, 14, 10, 5, 0, 0, time.UTC)
	got, ok := c.Next(base)
	if !ok || !got.Equal(base.Add(5*time.Minute)) {
		t.Fatalf("Next = %v ok=%v", got, ok)
	}
}

func TestCronDueBetween(t *testing.T) {
	c := mustCron(t, "*/5 * * * *")
	after := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 14, 10, 17, 0, 0, time.UTC)
	due := c.DueBetween(after, now, 10)
	if len(due) != 3 {
		t.Fatalf("due = %v", due)
	}
	if !due[0].Equal(after.Add(5*time.Minute)) || !due[2].Equal(after.Add(15*time.Minute)) {
		t.Fatalf("due = %v", due)
	}
}

func TestCronDomDowOr(t *testing.T) {
	c := mustCron(t, "0 0 1 * 1")
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	got, ok := c.Next(base)
	if !ok || got.Day() != 16 {
		t.Fatalf("dom/dow OR: %v ok=%v", got, ok)
	}
}

func TestCronInvalid(t *testing.T) {
	for _, expr := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "*/0 * * * *", "a * * * *", "0 0 0 * *"} {
		if _, err := ParseCron(expr); err == nil {
			t.Errorf("ParseCron(%q) want error", expr)
		}
	}
}
