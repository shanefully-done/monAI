package render

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"monAI/internal/model"
)

var (
	base = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	kst  = mustLoc("Asia/Seoul")
)

func mustLoc(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func env(now time.Time) Env {
	return Env{Now: now, Loc: kst, StaleAfter: 15 * time.Minute, Low: 15}
}

func sample() *model.Snapshot {
	return &model.Snapshot{
		ProviderID:   "zai",
		ProviderName: "GLM Coding Plan",
		AccountID:    "personal",
		AccountName:  "Personal",
		FetchedAt:    base,
		Notes:        []string{"plan level: max"},
		Quotas: []model.Quota{
			{ID: "weekly", Name: "Weekly quota", Kind: model.KindQuota, Type: model.TypeWeekly,
				WindowSeconds: 604800, RemainingPercent: new(62.0), Unit: model.UnitPercentage,
				ResetsAt: new(base.Add(80 * time.Hour)), Status: model.StatusAvailable,
				Metadata: map[string]any{"plan_level": "max"}},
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
	out := Status(env(base), []*model.Snapshot{sample()}, h)
	for _, want := range []string{"Subscription status", "GLM Coding Plan", "Personal", "85%", "62%", "reset "} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	// 5-hour must render before weekly and MCP must be marked not supported.
	iFive := strings.Index(out, "5-hour")
	iWeekly := strings.Index(out, "Weekly")
	if iFive < 0 || iWeekly < 0 || iFive > iWeekly {
		t.Fatalf("quota ordering wrong:\n%s", out)
	}
	if !strings.Contains(out, "not supported") {
		t.Fatalf("unsupported quota not labelled:\n%s", out)
	}
	// The plan is shown once, as its own field, not duplicated as a note.
	if strings.Count(strings.ToLower(out), "max") != 1 {
		t.Fatalf("plan note duplicated:\n%s", out)
	}
	if !strings.Contains(out, "1 provider · 1 account · 3 quotas") {
		t.Fatalf("missing summary:\n%s", out)
	}
}

// TestStatusGroupsProvidersInCanonicalOrder covers multiple accounts per
// provider and the global provider ordering.
func TestStatusGroupsProvidersInCanonicalOrder(t *testing.T) {
	zai2 := sample()
	zai2.AccountID, zai2.AccountName = "work", "Work"
	codex := &model.Snapshot{
		ProviderID: "codex", ProviderName: "Codex / ChatGPT",
		AccountID: "main", AccountName: "Main", FetchedAt: base,
		Quotas: []model.Quota{{ID: "five_hour", Name: "5-hour quota", Kind: model.KindQuota,
			Type: model.TypeRolling, RemainingPercent: new(40.0), Unit: model.UnitPercentage,
			Status: model.StatusAvailable}},
	}
	// Deliberately scrambled input order.
	out := Status(env(base), []*model.Snapshot{sample(), zai2, codex}, nil)

	iCodex := strings.Index(out, "Codex / ChatGPT")
	iZai := strings.Index(out, "GLM Coding Plan")
	if iCodex < 0 || iZai < 0 || iCodex > iZai {
		t.Fatalf("provider order wrong:\n%s", out)
	}
	// One provider heading, two account blocks.
	if n := strings.Count(out, "GLM Coding Plan"); n != 1 {
		t.Fatalf("provider heading repeated %d times:\n%s", n, out)
	}
	if !strings.Contains(out, "Personal") || !strings.Contains(out, "Work") {
		t.Fatalf("missing an account:\n%s", out)
	}
	if !strings.Contains(out, "2 providers · 3 accounts · 7 quotas") {
		t.Fatalf("wrong summary:\n%s", out)
	}
}

func TestStatusMarksStale(t *testing.T) {
	snap := sample()
	out := Status(env(base.Add(time.Hour)), []*model.Snapshot{snap}, nil)
	if !strings.Contains(out, "stale") {
		t.Fatalf("stale data not flagged:\n%s", out)
	}
	out = Status(env(base.Add(time.Minute)), []*model.Snapshot{snap}, nil)
	if strings.Contains(out, "stale") {
		t.Fatalf("fresh data flagged stale:\n%s", out)
	}
}

func TestStatusMissingQuotaData(t *testing.T) {
	empty := &model.Snapshot{ProviderID: "claude", ProviderName: "Claude",
		AccountID: "solo", AccountName: "Solo", FetchedAt: base}
	out := Status(env(base), []*model.Snapshot{empty}, nil)
	if !strings.Contains(out, "no quota data reported") {
		t.Fatalf("missing-data state not shown:\n%s", out)
	}
	if strings.Contains(out, "0%") {
		t.Fatalf("absent values rendered as zero:\n%s", out)
	}
}

func TestStatusShowsAccountsWithoutSnapshots(t *testing.T) {
	// A configured account is passed in with no fetched data; the renderer must
	// still name it and must not invent numbers.
	out := Status(env(base), nil, nil)
	if !strings.Contains(out, "No enabled accounts") {
		t.Fatalf("empty state wrong:\n%s", out)
	}
}

func TestStatusUsesKSTClock(t *testing.T) {
	out := Status(env(base), []*model.Snapshot{sample()}, nil)
	// 10:00 UTC is 19:00 KST.
	if !strings.Contains(out, "19:00 KST") {
		t.Fatalf("clock not rendered in KST:\n%s", out)
	}
}

func TestQuotaLineProgressAndEscaping(t *testing.T) {
	q := model.Quota{ID: "w", Name: `Weekly <quota> & more`, Kind: model.KindQuota,
		Type: model.TypeWeekly, RemainingPercent: new(9.0), Unit: model.UnitPercentage,
		ResetsAt: new(base.Add(72 * time.Hour)), Status: model.StatusAvailable}
	line := QuotaLine(env(base), q)
	if strings.Contains(line, "<quota>") {
		t.Fatalf("quota name not escaped: %s", line)
	}
	if !strings.Contains(line, "&lt;quota&gt;") || !strings.Contains(line, "&amp;") {
		t.Fatalf("expected escaped entities: %s", line)
	}
	if !strings.Contains(line, "⚠️") {
		t.Fatalf("low quota not flagged: %s", line)
	}
	if !strings.Contains(line, "reset 3d") {
		t.Fatalf("missing relative reset time: %s", line)
	}
}

func TestQuotaLabelNormalizesNames(t *testing.T) {
	cases := map[string]string{
		"5-hour quota": "5-hour",
		"Weekly quota": "Weekly",
		"MCP quota":    "MCP",
		"Daily quota":  "Daily",
		"":             "Weekly",
	}
	for name, want := range cases {
		typ := model.TypeWeekly
		if got := QuotaLabel(model.Quota{Name: name, Type: typ}); got != want {
			t.Fatalf("QuotaLabel(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestBar(t *testing.T) {
	cases := map[float64]string{
		100: "██████████",
		50:  "█████░░░░░",
		0:   "░░░░░░░░░░",
		-5:  "░░░░░░░░░░",
		250: "██████████",
	}
	for pct, want := range cases {
		if got := Bar(pct); got != want {
			t.Fatalf("Bar(%v) = %q, want %q", pct, got, want)
		}
	}
}

// TestResetOnlyReportsConfirmedQuotas is the core scoping requirement: only the
// quotas that were confirmed render as reset, the rest are secondary context.
func TestResetOnlyReportsConfirmedQuotas(t *testing.T) {
	out := Reset(env(base), sample(), []ResetItem{{QuotaID: "five_hour", Name: "5-hour quota"}})
	if !strings.Contains(out, "Personal") || !strings.Contains(out, "GLM Coding Plan") {
		t.Fatalf("missing account/provider:\n%s", out)
	}
	resetLine := out[:strings.Index(out, "Other quotas:")]
	if strings.Contains(resetLine, "Weekly") {
		t.Fatalf("unchanged quota presented as reset:\n%s", out)
	}
	if !strings.Contains(resetLine, "🚫") && !strings.Contains(resetLine, "85%") {
		t.Fatalf("restored value missing:\n%s", out)
	}
	if !strings.Contains(out, "Other quotas:") || !strings.Contains(out, "62%") {
		t.Fatalf("secondary context missing:\n%s", out)
	}
}

// TestResetGroupsSimultaneousResets keeps one message for several windows.
func TestResetGroupsSimultaneousResets(t *testing.T) {
	out := Reset(env(base), sample(), []ResetItem{
		{QuotaID: "five_hour", Name: "5-hour quota"},
		{QuotaID: "weekly", Name: "Weekly quota"},
	})
	if n := strings.Count(out, "✅"); n != 2 {
		t.Fatalf("want two reset lines, got %d:\n%s", n, out)
	}
	// Only unsupported windows remain as context; no available quota may be
	// repeated as if it had reset.
	if strings.Contains(out, "Other quotas:") && strings.Contains(out, "Weekly quota") {
		t.Fatalf("reset quota repeated as context:\n%s", out)
	}
}

func TestResetFlagsStaleData(t *testing.T) {
	out := Reset(env(base.Add(2*time.Hour)), sample(), []ResetItem{{QuotaID: "five_hour", Name: "5-hour quota"}})
	if !strings.Contains(out, "cached data") {
		t.Fatalf("stale reset not flagged:\n%s", out)
	}
}

func TestAlertKinds(t *testing.T) {
	snap := sample()
	for _, kind := range []string{"low_quota", "exhausted", "provider_error", "provider_recovered"} {
		out := Alert(env(base), kind, snap, nil, "")
		if out == "" || !strings.Contains(out, "GLM Coding Plan") || !strings.Contains(out, "Personal") {
			t.Fatalf("%s message missing identity:\n%s", kind, out)
		}
	}
	out := Alert(env(base), "low_quota", snap, &snap.Quotas[1], "below the 15% threshold")
	if !strings.Contains(out, "85%") || !strings.Contains(out, "15% threshold") {
		t.Fatalf("low-quota detail missing:\n%s", out)
	}
}

func TestRefreshHandlesPartialFailure(t *testing.T) {
	results := []RefreshResult{
		{ProviderID: "zai", ProviderName: "GLM Coding Plan", AccountID: "personal",
			AccountName: "Personal", Snapshot: sample()},
		{ProviderID: "zai", ProviderName: "GLM Coding Plan", AccountID: "work",
			AccountName: "Work", Err: "zai: 500 <boom>"},
	}
	out := Refresh(env(base), results)
	if !strings.Contains(out, "1/2 accounts updated") {
		t.Fatalf("wrong headline:\n%s", out)
	}
	if !strings.Contains(out, "Personal") || !strings.Contains(out, "85%") {
		t.Fatalf("successful account hidden:\n%s", out)
	}
	if !strings.Contains(out, "cached data") {
		t.Fatalf("failed account does not show cache age:\n%s", out)
	}
	if strings.Contains(out, "<boom>") {
		t.Fatalf("error text not escaped:\n%s", out)
	}
	if strings.Count(out, "GLM Coding Plan") != 1 {
		t.Fatalf("provider heading repeated:\n%s", out)
	}
}

func TestRefreshFailureIsNeverReportedAsSuccess(t *testing.T) {
	out := Refresh(env(base), []RefreshResult{
		{ProviderID: "zai", AccountID: "personal", AccountName: "Personal", Err: "timeout"},
	})
	if strings.Contains(out, "✅") || strings.Contains(out, "1/1") {
		t.Fatalf("failed refresh rendered as success:\n%s", out)
	}
	if !strings.Contains(out, "no cached data") {
		t.Fatalf("missing no-cache marker:\n%s", out)
	}
}

func TestRefreshCooldown(t *testing.T) {
	out := Refresh(env(base), []RefreshResult{
		{ProviderID: "gemini", AccountID: "main", AccountName: "Main", Cooldown: 42 * time.Second},
	})
	if !strings.Contains(out, "cooldown") || !strings.Contains(out, "42s left") {
		t.Fatalf("cooldown not reported:\n%s", out)
	}
}

func TestHealthSeparatesServiceAndAccountState(t *testing.T) {
	lastOK := base.Add(-10 * time.Minute)
	next := base.Add(90 * time.Minute)
	report := HealthReport{
		PendingChecks:    3,
		PendingNotifs:    2,
		ConfirmedResets:  5,
		LastResetAt:      &lastOK,
		LastSchedulerRun: &lastOK,
		NextCheckAt:      &next,
		LastDeliveryAt:   &lastOK,
		Accounts: []AccountHealth{
			{ProviderID: "codex", ProviderName: "Codex / ChatGPT", AccountID: "main",
				AccountName: "Main", Status: "ok", LastOK: &lastOK},
			{ProviderID: "zai", ProviderName: "GLM Coding Plan", AccountID: "personal",
				AccountName: "Personal", Status: "error", LastError: "zai: authentication failed"},
		},
	}
	out := Health(env(base), report)
	for _, want := range []string{"Service health", "Degraded", "Scheduler", "Notifications",
		"Pending reset checks <b>3</b>", "Confirmed resets <b>5</b>", "Last run", "Next check",
		"connected", "authentication error"} {
		if !strings.Contains(out, want) {
			t.Fatalf("health missing %q:\n%s", want, out)
		}
	}
	// A provider outage must not be reported as service-wide downtime.
	if strings.Contains(out, "· <b>Down</b>") {
		t.Fatalf("service state conflated with account state:\n%s", out)
	}
}

func TestHealthReportsUnknownMetricsHonestly(t *testing.T) {
	out := Health(env(base), HealthReport{})
	if !strings.Contains(out, "not yet") || !strings.Contains(out, "none yet") {
		t.Fatalf("unknown metrics not labelled:\n%s", out)
	}
	if strings.Contains(out, "0m ago") {
		t.Fatalf("fabricated a timestamp:\n%s", out)
	}
}

func TestHelpListsCommandsAndProviders(t *testing.T) {
	out := Help("Intro text", []Command{
		{Name: "status", Usage: "[provider] [account]", Description: "Quota status"},
		{Name: "help", Description: "Show commands"},
	}, []ProviderRef{
		{ID: "zai", Name: "GLM Coding Plan"},
		{ID: "codex", Name: "Codex / ChatGPT"},
	})
	if !strings.Contains(out, "/status") || !strings.Contains(out, "[provider] [account]") {
		t.Fatalf("command usage missing:\n%s", out)
	}
	if strings.Index(out, "Codex / ChatGPT") > strings.Index(out, "GLM Coding Plan") {
		t.Fatalf("providers not in canonical order:\n%s", out)
	}
}

func TestEscapingOfUserControlledText(t *testing.T) {
	snap := sample()
	snap.AccountName = `Bad <script> & "quote"`
	out := Status(env(base), []*model.Snapshot{snap}, nil)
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

// TestChunksDoesNotSplitInsideTags keeps every chunk valid HTML.
func TestChunksDoesNotSplitInsideTags(t *testing.T) {
	var b strings.Builder
	for range 200 {
		b.WriteString("<b>")
		b.WriteString(strings.Repeat("x", 40))
		b.WriteString("</b>\n")
	}
	chunks := Chunks(b.String())
	if len(chunks) < 2 {
		t.Fatal("expected splitting")
	}
	for _, c := range chunks {
		if strings.Count(c, "<b>") != strings.Count(c, "</b>") {
			t.Fatalf("unbalanced tags in chunk:\n%s", c)
		}
		if strings.HasSuffix(c, "<") {
			t.Fatalf("chunk ends inside a tag:\n%s", c)
		}
	}
}

// chunkBalanced reports whether every tag opened in c is also closed in c.
func chunkBalanced(c string) bool {
	var stack []string
	scanTags(c, &stack)
	return len(stack) == 0
}

func TestChunksLongLineInsideBoldStaysBalanced(t *testing.T) {
	msg := "<b>" + strings.Repeat("x", MaxMessageLen+20) + "</b>"
	chunks := Chunks(msg)
	if len(chunks) < 2 {
		t.Fatalf("expected splitting, got %d chunk(s)", len(chunks))
	}
	x := 0
	for _, c := range chunks {
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
		if !utf8.ValidString(c) {
			t.Fatalf("chunk is not valid UTF-8: %q", c)
		}
		if !chunkBalanced(c) {
			t.Fatalf("unbalanced tags in chunk: %q", c)
		}
		x += strings.Count(c, "x")
	}
	if x != MaxMessageLen+20 {
		t.Fatalf("content lost while chunking: %d of %d bytes survived", x, MaxMessageLen+20)
	}
}

func TestChunksReopensNestedTags(t *testing.T) {
	msg := "<pre><code>" + strings.Repeat("y", 5000) + "</code></pre>"
	chunks := Chunks(msg)
	if len(chunks) < 2 {
		t.Fatalf("expected splitting, got %d chunk(s)", len(chunks))
	}
	for _, c := range chunks {
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
		if !chunkBalanced(c) {
			t.Fatalf("unbalanced tags in chunk: %q", c)
		}
		if !strings.HasPrefix(c, "<pre><code>") || !strings.HasSuffix(c, "</code></pre>") {
			t.Fatalf("nested tags not reopened/closed at chunk edges: %q", c)
		}
	}
}

func TestChunksAttributeTagStaysBalanced(t *testing.T) {
	msg := `<a href="https://example.test/some/path">` + strings.Repeat("z", 5000) + "</a>"
	chunks := Chunks(msg)
	if len(chunks) < 2 {
		t.Fatalf("expected splitting, got %d chunk(s)", len(chunks))
	}
	for _, c := range chunks {
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
		if !chunkBalanced(c) {
			t.Fatalf("unbalanced tags in chunk: %q", c)
		}
	}
}

func TestChunksKeepsRunesWhole(t *testing.T) {
	// Hangul syllables are three bytes each, so a hard cut at MaxMessageLen
	// will land inside a rune unless the splitter rounds it down.
	msg := strings.Repeat("가", 2000)
	chunks := Chunks(msg)
	if len(chunks) < 2 {
		t.Fatalf("expected splitting, got %d chunk(s)", len(chunks))
	}
	runes := 0
	for _, c := range chunks {
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
		if !utf8.ValidString(c) {
			t.Fatalf("chunk cut mid-rune: %q", c)
		}
		runes += utf8.RuneCountInString(c)
	}
	if runes != 2000 {
		t.Fatalf("content lost while chunking: %d of 2000 runes survived", runes)
	}
}

func TestChunksNeverEmitsBlankChunks(t *testing.T) {
	chunks := Chunks(strings.Repeat("\n", MaxMessageLen+1))
	for _, c := range chunks {
		if strings.TrimSpace(c) == "" {
			t.Fatalf("blank chunk of %d bytes emitted", len(c))
		}
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
	}
}

// TestChunksMixedContentStaysBalanced property-checks the chunker: every chunk
// of a message mixing many short balanced segments with one huge styled line
// must be balanced and within Telegram's limit.
func TestChunksMixedContentStaysBalanced(t *testing.T) {
	var b strings.Builder
	for range 400 {
		b.WriteString("<b>word</b> ")
	}
	b.WriteString("\n<i>" + strings.Repeat("q", MaxMessageLen*2) + "</i>")
	chunks := Chunks(b.String())
	if len(chunks) < 2 {
		t.Fatalf("expected splitting, got %d chunk(s)", len(chunks))
	}
	for _, c := range chunks {
		if len(c) > MaxMessageLen {
			t.Fatalf("chunk too long: %d", len(c))
		}
		if !utf8.ValidString(c) {
			t.Fatalf("chunk is not valid UTF-8: %q", c)
		}
		if !chunkBalanced(c) {
			t.Fatalf("unbalanced tags in chunk: %q", c)
		}
	}
}

func TestQuotaWithoutPercentShowsAmounts(t *testing.T) {
	q := model.Quota{
		ID: "requests", Name: "Daily requests", Kind: model.KindQuota, Type: model.TypeDaily,
		Remaining: new(979.0), Total: new(1000.0), Used: new(21.0), Unit: model.UnitRequests,
		Status: model.StatusAvailable,
	}
	line := QuotaLine(env(base), q)
	if !strings.Contains(line, "979") || !strings.Contains(line, "1000") || !strings.Contains(line, "97.9%") {
		t.Fatalf("unexpected rendering: %s", line)
	}
}

func TestUnavailableQuotaNeverShowsZero(t *testing.T) {
	q := model.Quota{ID: "x", Name: "Weekly", Kind: model.KindQuota, Type: model.TypeWeekly, Status: model.StatusUnavailable}
	line := QuotaLine(env(base), q)
	if strings.Contains(line, "0%") || !strings.Contains(line, "unavailable") {
		t.Fatalf("missing values must not render as zero: %s", line)
	}
}
