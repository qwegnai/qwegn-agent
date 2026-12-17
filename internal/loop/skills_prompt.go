package loop

import (
	"context"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const (
	maxInlineGlobalSkills    = 25
	maxSystemPromptSkills    = 40
	maxShortlistCatalog      = 120
	maxSidecarSelectedSkills = 5
)

// SkillSelector shortlists global skills via Qwegn Decision Sidecar (POST /v1/cognitive/skills).
type SkillSelector interface {
	SelectSkills(ctx context.Context, req engine.SkillSelectRequest) (engine.SkillSelectResponse, error)
}

func splitDiscoveredSkills(entries []config.SkillEntry) (core, global []config.SkillEntry) {
	for _, e := range entries {
		if e.Source == config.SkillSourceGlobal {
			global = append(global, e)
		} else {
			core = append(core, e)
		}
	}
	return core, global
}

func buildSystemSkillsSection(workspacePath, homeDir string) (section string, hasAny bool) {
	all := config.DiscoverSkills(workspacePath, homeDir)
	if len(all) == 0 {
		return "", false
	}
	core, global := splitDiscoveredSkills(all)
	listed := make([]config.SkillEntry, 0, min(len(all), maxSystemPromptSkills))
	listed = append(listed, core...)
	truncatedGlobal := len(global) > maxInlineGlobalSkills
	if !truncatedGlobal {
		listed = append(listed, global...)
	}
	if len(listed) > maxSystemPromptSkills {
		listed = listed[:maxSystemPromptSkills]
	}

	var b strings.Builder
	b.WriteString("<available_skills>\n")
	b.WriteString("When a task matches a skill below, call load_skill(name) to read its full instructions before proceeding.\n")
	for _, entry := range listed {
		b.WriteString(config.FormatSkillHeaderLine(entry))
		b.WriteByte('\n')
	}
	if truncatedGlobal {
		b.WriteString("Additional global skills are shortlisted per turn when relevant; call load_skill(name) to read any listed skill.\n")
	}
	b.WriteString("</available_skills>")
	return b.String(), true
}

func selectTurnGlobalSkillsBlock(
	ctx context.Context,
	selector SkillSelector,
	workspacePath, homeDir, userPrompt string,
	explicitRefs []ContextRef,
) string {
	if selector == nil || strings.TrimSpace(userPrompt) == "" {
		return ""
	}
	_, global := splitDiscoveredSkills(config.DiscoverSkills(workspacePath, homeDir))
	if len(global) <= maxInlineGlobalSkills {
		return ""
	}

	catalog, byNorm := buildGlobalSkillCatalog(global, explicitRefs)
	if len(catalog) == 0 {
		return ""
	}

	pickedNames := queryShortlistedGlobalSkills(ctx, selector, userPrompt, catalog)
	if len(pickedNames) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("<suggested_global_skills>\n")
	b.WriteString("Relevant global skills matched for this request (call load_skill(name) to read full instructions if helpful):\n")
	seen := make(map[string]bool, len(pickedNames))
	added := 0
	for _, rawName := range pickedNames {
		norm := strings.ToLower(strings.TrimSpace(rawName))
		entry, ok := byNorm[norm]
		if !ok || seen[norm] {
			continue
		}
		seen[norm] = true
		b.WriteString(config.FormatSkillHeaderLine(entry))
		b.WriteByte('\n')
		added++
		if added >= maxSidecarSelectedSkills {
			break
		}
	}
	if added == 0 {
		return ""
	}
	b.WriteString("</suggested_global_skills>")
	return b.String()
}

func buildGlobalSkillCatalog(global []config.SkillEntry, explicitRefs []ContextRef) ([]engine.SkillDescriptor, map[string]config.SkillEntry) {
	explicit := make(map[string]bool)
	for _, ref := range explicitRefs {
		if strings.EqualFold(ref.Kind, "skill") {
			explicit[strings.ToLower(strings.TrimSpace(ref.SkillName))] = true
		}
	}
	catalog := make([]engine.SkillDescriptor, 0, len(global))
	byNorm := make(map[string]config.SkillEntry, len(global))
	for _, entry := range global {
		norm := strings.ToLower(strings.TrimSpace(entry.Name))
		if norm == "" || explicit[norm] {
			continue
		}
		byNorm[norm] = entry
		catalog = append(catalog, engine.SkillDescriptor{
			Name:         entry.Name,
			Description:  entry.Description,
			Path:         entry.Path,
			ExistsOnDisk: true,
		})
	}
	return catalog, byNorm
}

func queryShortlistedGlobalSkills(ctx context.Context, selector SkillSelector, userPrompt string, catalog []engine.SkillDescriptor) []string {
	var picked []string
	for start := 0; start < len(catalog) && len(picked) < maxSidecarSelectedSkills; start += maxShortlistCatalog {
		end := min(start+maxShortlistCatalog, len(catalog))
		resp, err := selector.SelectSkills(ctx, engine.SkillSelectRequest{
			UserTurn:    userPrompt,
			Catalog:     catalog[start:end],
			MaxSelected: maxSidecarSelectedSkills,
		})
		if err != nil {
			continue
		}
		if len(resp.Selected) > 0 {
			picked = append(picked, resp.Selected...)
			continue
		}
		if resp.NeedsSkill && len(resp.Shortlisted) > 0 {
			limit := min(3, len(resp.Shortlisted))
			picked = append(picked, resp.Shortlisted[:limit]...)
		}
	}
	return picked
}
