package model

import (
	"testing"
	"time"
)

func TestPercent(t *testing.T) {
	tests := []struct {
		name      string
		remaining *float64
		total     *float64
		wantNil   bool
		want      float64
	}{
		{"both known", new(30.0), new(120.0), false, 25},
		{"zero total", new(0.0), new(0.0), true, 0},
		{"missing remaining", nil, new(120.0), true, 0},
		{"missing total", new(30.0), nil, true, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Percent(tc.remaining, tc.total)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("want nil, got %v", *got)
				}
				return
			}
			if got == nil {
				t.Fatal("want value, got nil")
			}
			if diff := *got - tc.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("want %v, got %v", tc.want, *got)
			}
		})
	}
}

func TestTotalFrom(t *testing.T) {
	if got := TotalFrom(new(10.0), new(5.0)); got == nil || *got != 15 {
		t.Fatalf("want 15, got %v", got)
	}
	if got := TotalFrom(nil, new(5.0)); got != nil {
		t.Fatal("missing remaining must stay nil, never zero")
	}
}

func TestSortedQuotas(t *testing.T) {
	reset := time.Unix(1_800_000_000, 0)
	in := []Quota{
		{ID: "monthly", Type: TypeMonthly, WindowSeconds: 2592000},
		{ID: "weekly", Type: TypeWeekly, WindowSeconds: 604800},
		{ID: "five_hour", Type: TypeRolling, WindowSeconds: 18000},
		{ID: "unknown", Type: TypeOther},
	}
	got := SortedQuotas(in)
	want := []string{"five_hour", "weekly", "monthly", "unknown"}
	for i := range want {
		if got[i].ID != want[i] {
			t.Fatalf("position %d: want %s got %s", i, want[i], got[i].ID)
		}
	}
	// input must not be mutated
	if in[0].ID != "monthly" {
		t.Fatal("SortedQuotas mutated its input")
	}
	_ = reset
}

func TestQuotaStatusValid(t *testing.T) {
	for _, s := range []QuotaStatus{StatusAvailable, StatusUnavailable, StatusUnsupported, StatusError} {
		if !s.Valid() {
			t.Fatalf("%s should be valid", s)
		}
	}
	if QuotaStatus("bogus").Valid() {
		t.Fatal("bogus status should be invalid")
	}
}
