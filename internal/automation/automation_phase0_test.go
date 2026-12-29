package automation_test

import (
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/automation"
	"github.com/qwegnai/qwegn-agent/internal/config"
)

func TestValidateDraftRejectsOutOfRangeBudgets(t *testing.T) {
	t.Parallel()
	base := automation.DraftInput{
		Name:          "Budgeted",
		Prompt:        "Check",
		TriggerType:   "cron",
		TriggerConfig: []byte(`{"expr":"0 9 * * *","timezone":"UTC"}`),
	}
	for _, mut := range []func(*automation.DraftInput){
		func(d *automation.DraftInput) { d.MaxSteps = 101 },
		func(d *automation.DraftInput) { d.MaxSteps = -1 },
		func(d *automation.DraftInput) { d.MaxTokensIn = -5 },
		func(d *automation.DraftInput) { d.MaxAttempts = 6 },
	} {
		d := base
		mut(&d)
		res, _ := automation.ValidateDraft(d, t.TempDir(), config.ToolRules{}, 4096, time.Now().UTC())
		if res.Valid || !strings.Contains(strings.Join(res.Errors, "; "), "max_") {
			t.Fatalf("expected invalid draft with budget error, got %+v", res)
		}
	}
	good := base
	good.MaxSteps, good.MaxTokensIn, good.MaxTokensOut, good.MaxAttempts = 5, 1000, 500, 3
	res, _ := automation.ValidateDraft(good, t.TempDir(), config.ToolRules{}, 4096, time.Now().UTC())
	if !res.Valid {
		t.Fatalf("valid budget draft rejected: %v", res.Errors)
	}
}
