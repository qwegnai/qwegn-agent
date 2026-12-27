package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	maxPlanItems     = 32
	maxPlanTitleLen  = 160
	maxPlanItemIDLen = 64
	maxPlanItemTitle = 240
	maxPlanItemNote  = 300
)

type updatePlanArgs struct {
	Title string           `json:"title"`
	Items []updatePlanItem `json:"items"`
}

type updatePlanItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Note   string `json:"note"`
}

func updatePlanToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "update_plan",
			Description: "Create or update the structured task checklist shown to the user for this session. Call it immediately after completing each checklist step (mark that item done) and when starting a new step (mark it in_progress); never defer status updates until the end of the turn.",
			Parameters:  json.RawMessage(`{"type":"object","required":["items"],"properties":{"title":{"type":"string","description":"Optional short heading for the current plan"},"items":{"type":"array","maxItems":32,"items":{"type":"object","required":["id","title","status"],"properties":{"id":{"type":"string"},"title":{"type":"string"},"status":{"type":"string","enum":["pending","in_progress","done","blocked"]},"note":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false}`),
		},
	}
}

func newUpdatePlanTool(plans PlanStore) Tool {
	return &builtinTool{
		name:     "update_plan",
		mutating: false,
		def:      updatePlanToolDef(),
		fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
			return executeUpdatePlan(ctx, env, plans, args)
		},
	}
}

func executeUpdatePlan(ctx context.Context, env ExecEnv, plans PlanStore, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args updatePlanArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if args.Items == nil {
		return Output{}, fmt.Errorf("%w: items array is required", ErrInvalidArgs)
	}
	if len(args.Items) > maxPlanItems {
		return Output{}, fmt.Errorf("%w: at most %d plan items allowed", ErrInvalidArgs, maxPlanItems)
	}

	planTitle := strings.TrimSpace(args.Title)
	if utf8.RuneCountInString(planTitle) > maxPlanTitleLen {
		return Output{}, fmt.Errorf("%w: plan title exceeds %d characters", ErrInvalidArgs, maxPlanTitleLen)
	}

	items, counts, err := parseAndValidatePlanItems(args.Items)
	if err != nil {
		return Output{}, err
	}

	saved := store.SessionPlan{
		SessionID: env.SessionID,
		Title:     planTitle,
		Items:     items,
		UpdatedAt: time.Now().UTC(),
	}
	if plans != nil {
		saved, err = plans.UpsertSessionPlan(ctx, saved)
		if err != nil {
			return Output{}, fmt.Errorf("update_plan: %w", err)
		}
	}
	if env.OnPlanUpdated != nil {
		env.OnPlanUpdated(saved)
	}

	resp, err := json.Marshal(map[string]any{
		"title":       saved.Title,
		"total":       len(saved.Items),
		"done":        counts[store.PlanItemDone],
		"in_progress": counts[store.PlanItemInProgress],
		"pending":     counts[store.PlanItemPending],
		"blocked":     counts[store.PlanItemBlocked],
		"items":       saved.Items,
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: resp}, nil
}

func parseAndValidatePlanItems(rawItems []updatePlanItem) ([]store.PlanItem, map[store.PlanItemStatus]int, error) {
	items := make([]store.PlanItem, 0, len(rawItems))
	seen := make(map[string]struct{}, len(rawItems))
	counts := make(map[store.PlanItemStatus]int, 4)

	for i, raw := range rawItems {
		item, err := validatePlanItem(i, raw, seen)
		if err != nil {
			return nil, nil, err
		}
		counts[item.Status]++
		items = append(items, item)
	}
	return items, counts, nil
}

func validatePlanItem(idx int, raw updatePlanItem, seen map[string]struct{}) (store.PlanItem, error) {
	id := strings.TrimSpace(raw.ID)
	if id == "" || utf8.RuneCountInString(id) > maxPlanItemIDLen {
		return store.PlanItem{}, fmt.Errorf("%w: item[%d].id must be 1..%d characters", ErrInvalidArgs, idx, maxPlanItemIDLen)
	}
	if _, dup := seen[id]; dup {
		return store.PlanItem{}, fmt.Errorf("%w: duplicate plan item id %q", ErrInvalidArgs, id)
	}
	seen[id] = struct{}{}

	title := strings.TrimSpace(raw.Title)
	if title == "" || utf8.RuneCountInString(title) > maxPlanItemTitle {
		return store.PlanItem{}, fmt.Errorf("%w: item[%d].title must be 1..%d characters", ErrInvalidArgs, idx, maxPlanItemTitle)
	}

	status := store.PlanItemStatus(strings.TrimSpace(raw.Status))
	if !status.Valid() {
		return store.PlanItem{}, fmt.Errorf("%w: item[%d].status %q must be pending|in_progress|done|blocked", ErrInvalidArgs, idx, raw.Status)
	}

	note := strings.TrimSpace(raw.Note)
	if utf8.RuneCountInString(note) > maxPlanItemNote {
		return store.PlanItem{}, fmt.Errorf("%w: item[%d].note exceeds %d characters", ErrInvalidArgs, idx, maxPlanItemNote)
	}
	return store.PlanItem{
		ID:     id,
		Title:  title,
		Status: status,
		Note:   note,
	}, nil
}
