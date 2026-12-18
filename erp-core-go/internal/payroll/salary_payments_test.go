package payroll

import "testing"

func TestMonthName(t *testing.T) {
	cases := map[[2]int]string{{1, 2026}: "Jan 2026", {12, 2025}: "Dec 2025", {13, 2026}: "13/2026"}
	for in, want := range cases {
		if got := monthName(in[0], in[1]); got != want {
			t.Errorf("monthName(%d, %d) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestValidYMD(t *testing.T) {
	if !validYMD("2026-12-06") || validYMD("06-12-2026") || validYMD("2026-02-30") {
		t.Fatal("validYMD accepts only real YYYY-MM-DD dates")
	}
}
