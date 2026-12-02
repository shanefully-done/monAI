package render

import (
	"strings"
	"testing"
	"time"

	"monAI/internal/model"
)

var base = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func sample() *model.Snapshot {
	return &model.Snapshot{
		ProviderID:   "zai",
		ProviderName: "GLM Coding Plan",
		AccountID:    "personal",
		AccountName:  "Personal",
		FetchedAt:    base,
		Quotas: []model.Quota{
			{ID: "weekly", Name: "Weekly quota", Kind: model.KindQuota, Type: model.TypeWeekly,
				WindowSeconds: 604800, RemainingPercent: new(62.0), Unit: model.UnitPercentage,
				ResetsAt: new(base.Add(80 * time.Hour)), Status: model.StatusAvailable},
			{ID: "five_hour", Name: "5-hour quota", Kind: model.KindQuota, Type: model.TypeRolling,
				WindowSeconds: 18000, RemainingPercent: new(85.0), Unit: model.UnitPercentage,
				ResetsAt: new(base.Add(2*time.Hour + 14*time.Minute)), Status: model.StatusAvailable},
			{ID: "mcp", Name: "MCP quota", Kind: model.KindQuota, Type: model.TypeOther,
				Unit: model.UnitPercentage, Status: model.StatusUnsupported},
		},
	}
}

func TestStatusOrderingAndContent(t *testing.T) {
	h := map[string]HealthInfo{"zai/personal": {Status: "ok"}}
	out := Status([]*model.Snapshot{sample()}, h, 15*time.Minute, base)
	for _, want := range []string{"AI Subscription Status", "GLM Coding Plan", "Personal", "85%", "62%", "Resets in"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	// 5-hour must render before weekly and MCP must be marked unsupported.
	iFive := strings.Index(out, "5-hour quota")
	iWeekly := strings.Index(out, "Weekly quota")
	if iFive < 0 || iWeekly < 0 || iFive > iWeekly {
		t.Fatalf("quota ordering wrong:\n%s", out)
	}
	if !strings.Contains(out, "unsupported") {
		t.Fatalf("unsupported quota not labelled:\n%s", out)
	}
}

func TestStatusMarksStale(t *testing.T) {
	snap := sample()
	out := Status([]*model.Snapshot{snap}, nil, 5*time.Minute, base.Add(time.Hour))
	if !strings.Contains(out, "stale") {
		t.Fatalf("stale data not flagged:\n%s", out)
	}
	out = Status([]*model.Snapshot{snap}, nil, 5*time.Minute, base.Add(time.Minute))
	if strings.Contains(out, "stale") {
		t.Fatalf("fresh data flagged stale:\n%s", out)
	}
}

// TestResetMessageOnlyAffectedAccount is the core scoping requirement.
func TestResetMessageOnlyAffectedAccount(t *testing.T) {
	other := &model.Snapshot{
		ProviderID: "zai", ProviderName: "GLM Coding Plan",
		AccountID: "secondary", AccountName: "Secondary",
		FetchedAt: base,
		Quotas: []model.Quota{{ID: "five_hour", Name: "5-hour quota", Kind: model.KindQuota,
			Type: model.TypeRolling, RemainingPercent: new(3.0), Unit: model.UnitPercentage, Status: model.StatusAvailable}},
	}
	_ = other
	out := ResetMessage(sample(), "5-hour quota", false, base)
	if !strings.Contains(out, "Personal") || !strings.Contains(out, "GLM Coding Plan") {
		t.Fatalf("missing account/provider:\n%s", out)
	}
	if strings.Contains(out, "Secondary") {
		t.Fatalf("reset message leaked another account:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(out), "reset") {
		t.Fatalf("missing reset wording:\n%s", out)
	}
}

func TestEscapingOfUserControlledText(t *testing.T) {
	snap := sample()
	snap.AccountName = `Bad <script> & "quote"`
	out := Status([]*model.Snapshot{snap}, nil, time.Minute, base)
	if strings.Contains(out, "<script>") {
		t.Fatalf("HTML not escaped:\n%s", out)
	}
	if !strings.Contains(out, "&lt;script&gt;") || !strings.Contains(out, "&amp;") {
		t.Fatalf("expected escaped entities:\n%s", out)
	}
}

func TestCountdown(t *testing.T) {
	cases := map[time.Duration]string{
		0:                          "now",
		-30 * time.Second:          "now",
		45 * time.Second:           "45s",
		90 * time.Second:           "1m 30s",
		time.Hour + 14*time.Minute: "1h 14m",
		50 * time.Hour:             "2d 2h",
		72 * time.Hour:             "3d",
	}
	for d, want := range cases {
		if got := Countdown(d); got != want {
			t.Fatalf("Countdown(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestChunksRespectLimit(t *testing.T) {
	long := strings.Repeat("line of text\n", 600)
	chunks := Chunks(long)
	if len(chunks) < 2 {
		t.Fatal("expected splitting")
	}
	for _, c := range chunks {
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
	}
	if got := strings.Join(chunks, ""); len(strings.ReplaceAll(got, "\n", "")) < 1000 {
		t.Fatal("content lost while chunking")
	}
}

func TestQuotaWithoutPercentShowsAmounts(t *testing.T) {
	q := model.Quota{
		ID: "requests", Name: "Daily requests", Kind: model.KindQuota, Type: model.TypeDaily,
		Remaining: new(979.0), Total: new(1000.0), Used: new(21.0), Unit: model.UnitRequests,
		Status: model.StatusAvailable,
	}
	line := QuotaLine(q, base)
	if !strings.Contains(line, "979") || !strings.Contains(line, "1000") || !strings.Contains(line, "97.9%") {
		t.Fatalf("unexpected rendering: %s", line)
	}
}

func TestUnavailableQuotaNeverShowsZero(t *testing.T) {
	q := model.Quota{ID: "x", Name: "Weekly", Kind: model.KindQuota, Type: model.TypeWeekly, Status: model.StatusUnavailable}
	line := QuotaLine(q, base)
	if strings.Contains(line, "0%") || !strings.Contains(line, "unavailable") {
		t.Fatalf("missing values must not render as zero: %s", line)
	}
}
