package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const maxRerankBatchPassages = 32

// RawExecutionItem carries one tool's unscreened execution result for batch screening and budgeting.
type RawExecutionItem struct {
	ToolName string
	Output   Output
}

type batchPassageRef struct {
	id         string
	itemIndex  int
	chunkIndex int
	text       string
	toolName   string
}

type screenedItemResult struct {
	raw            []byte
	screened       bool
	filteredChunks []FilteredInjectionChunk
}

func errorsIsUnknownTool(err error) bool {
	return err != nil && errors.Is(err, ErrUnknownTool)
}

// FinalizeBatchOutputs screens all untrusted external outputs together via batched RerankScreen calls
// and applies the two-tier output budget to every item in original order.
func (r *Registry) FinalizeBatchOutputs(ctx context.Context, goal string, items []RawExecutionItem) ([]BudgetedOutput, error) {
	if len(items) == 0 {
		return nil, nil
	}
	screened := screenBatchExternalOutputs(ctx, r.screener, goal, items)
	out := make([]BudgetedOutput, len(items))
	var firstErr error
	for i, item := range items {
		res, err := r.budgetToolOutput(ctx, item.Output, screened[i].raw, screened[i].screened, screened[i].filteredChunks)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out[i] = res
	}
	if firstErr != nil {
		return out, firstErr
	}
	return out, nil
}

func screenBatchExternalOutputs(
	ctx context.Context,
	screener ScreenClient,
	goal string,
	items []RawExecutionItem,
) []screenedItemResult {
	results := make([]screenedItemResult, len(items))
	var externalIdx []int
	for i, item := range items {
		results[i].raw = item.Output.Raw
		if item.Output.FromExternal && len(item.Output.Raw) > 0 {
			externalIdx = append(externalIdx, i)
		}
	}
	if screener == nil || len(externalIdx) == 0 {
		return results
	}
	// Preserve single-item "chunk_N" IDs for exact compatibility with existing single-tool callers and tests.
	if len(externalIdx) == 1 {
		idx := externalIdx[0]
		raw, screened, filtered := screenExternalOutputDetailed(ctx, screener, items[idx].ToolName, goal, items[idx].Output.Raw)
		results[idx] = screenedItemResult{raw: raw, screened: screened, filteredChunks: filtered}
		return results
	}

	itemChunks := make(map[int][]string, len(externalIdx))
	var refs []batchPassageRef
	for _, idx := range externalIdx {
		chunks := chunkTextByChars(string(items[idx].Output.Raw), screenChunkMaxChars)
		itemChunks[idx] = chunks
		for ci, ch := range chunks {
			refs = append(refs, batchPassageRef{
				id:         fmt.Sprintf("item_%d_chunk_%d", idx, ci),
				itemIndex:  idx,
				chunkIndex: ci,
				text:       ch,
				toolName:   items[idx].ToolName,
			})
		}
	}

	keptByID, itemByID, transportFailed := runBatchedRerankScreen(ctx, screener, goal, refs)
	for _, idx := range externalIdx {
		applyScreenedChunks(&results[idx], idx, itemChunks[idx], keptByID, itemByID, transportFailed)
	}
	return results
}

func runBatchedRerankScreen(
	ctx context.Context,
	screener ScreenClient,
	goal string,
	refs []batchPassageRef,
) (keptByID map[string]bool, itemByID map[string]engine.RerankScreenItem, failedIDs map[string]bool) {
	keptByID = make(map[string]bool, len(refs))
	itemByID = make(map[string]engine.RerankScreenItem, len(refs))
	failedIDs = make(map[string]bool)

	for start := 0; start < len(refs); start += maxRerankBatchPassages {
		end := min(len(refs), start+maxRerankBatchPassages)
		sub := refs[start:end]
		passages := make([]engine.ScreenPassage, len(sub))
		for i, ref := range sub {
			passages[i] = engine.ScreenPassage{
				ID:       ref.id,
				Text:     ref.text,
				Metadata: map[string]string{"tool": ref.toolName},
			}
		}
		resp, err := screener.RerankScreen(ctx, engine.RerankScreenRequest{
			Query:              goal,
			Passages:           passages,
			RelevanceThreshold: 0.0,
			InjectionThreshold: 0.50,
			TopK:               len(passages),
		})
		if err != nil {
			for _, ref := range sub {
				failedIDs[ref.id] = true
			}
			continue
		}
		// Live Qwegn QWCognitiveRails returns a kept-only allowlist (omitting dropped/injected items).
		for _, item := range resp.Items {
			itemByID[item.ID] = item
			if item.Kept {
				keptByID[item.ID] = true
			}
		}
	}
	return keptByID, itemByID, failedIDs
}

func applyScreenedChunks(
	dst *screenedItemResult,
	itemIdx int,
	chunks []string,
	keptByID map[string]bool,
	itemByID map[string]engine.RerankScreenItem,
	failedIDs map[string]bool,
) {
	outChunks := make([]string, len(chunks))
	screened := false
	var filtered []FilteredInjectionChunk

	for ci, ch := range chunks {
		id := fmt.Sprintf("item_%d_chunk_%d", itemIdx, ci)
		if failedIDs[id] || keptByID[id] {
			outChunks[ci] = ch
			continue
		}
		outChunks[ci] = quarantinedMarker
		screened = true
		if len(filtered) < maxFilteredInjectionItems {
			item := itemByID[id]
			reason := ""
			if item.DroppedReason != nil {
				reason = strings.TrimSpace(*item.DroppedReason)
			}
			if reason == "" {
				reason = "prompt_injection"
			}
			filtered = append(filtered, FilteredInjectionChunk{
				ChunkIndex: ci,
				Score:      item.Injection,
				Reason:     reason,
				Excerpt:    capInjectionExcerpt(ch, maxFilteredExcerptRunes),
			})
		}
	}

	dst.raw = []byte(strings.Join(outChunks, "\n"))
	dst.screened = screened
	dst.filteredChunks = filtered
}
