package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

// ManageSkillsToolName is the canonical post-prefix tool name for skill discovery
// and composition (spec 09 §4).
const ManageSkillsToolName = "manage_skills"

const (
	// projectSkillRoot is the workspace-scoped skill root managed by this tool
	// (<workspace>/.qwg/skills/<name>/SKILL.md).
	projectSkillRoot = ".qwg/skills"
	// userSkillRoot is the user-global skill root (~/.qwg/skills/<name>/SKILL.md),
	// writable only through the approval-gated promote/global-remove flow (daemon
	// side; the Seatbelt shell red-line on ~/.qwg stays absolute).
	userSkillRoot = ".qwg/skills"
)

var skillNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ManageSkillsToolDef returns the schema for the post-prefix manage_skills tool.
func ManageSkillsToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        ManageSkillsToolName,
			Description: "Discover available skills, read a SKILL.md body, compose or update project skills at <workspace>/.qwg/skills/<name>/SKILL.md, promote a project skill to the user-global ~/.qwg/skills (approval card required), or remove a skill. The body must be a complete SKILL.md with --- frontmatter carrying name and description.",
			Parameters: json.RawMessage(`{
  "type": "object",
  "required": ["action"],
  "properties": {
    "action": {
      "type": "string",
      "enum": ["list", "read", "create", "update", "promote", "remove"],
      "description": "Query (list/read) or mutation (create/update/promote/remove) action."
    },
    "name": {
      "type": "string",
      "description": "Skill name (lowercase letters, digits, hyphens); required for every action except list."
    },
    "body": {
      "type": "string",
      "description": "Full SKILL.md content including --- frontmatter with name and description; required for create and update."
    },
    "scope": {
      "type": "string",
      "enum": ["project", "global"],
      "description": "Scope for remove; defaults to project. promote always targets the global root."
    }
  },
  "additionalProperties": false
}`),
		},
	}
}

func newManageSkillsTool(catalog *config.SkillCatalog) Tool {
	return &builtinTool{
		name:            ManageSkillsToolName,
		mutating:        false,
		concurrencySafe: false,
		def:             ManageSkillsToolDef(),
		fn: func(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
			return executeManageSkills(ctx, env, catalog, rawArgs)
		},
	}
}

type manageSkillsArgs struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	Body   string `json:"body"`
	Scope  string `json:"scope"`
}

func executeManageSkills(ctx context.Context, env ExecEnv, catalog *config.SkillCatalog, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args manageSkillsArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	switch action {
	case "list":
		return listSkillsOutput(env)
	case "read":
		return readSkillOutput(env, catalog, args.Name)
	case "create", "update", "promote", "remove":
	default:
		return Output{}, fmt.Errorf("%w: unsupported manage_skills action %q (allowed: list, read, create, update, promote, remove)", ErrInvalidArgs, args.Action)
	}
	name := strings.ToLower(strings.TrimSpace(args.Name))
	if !skillNameRE.MatchString(name) {
		return Output{}, fmt.Errorf("%w: skill name %q must match %q", ErrInvalidArgs, args.Name, skillNameRE.String())
	}
	switch action {
	case "create":
		return createProjectSkill(env, catalog, name, args.Body)
	case "update":
		return updateProjectSkill(env, catalog, name, args.Body)
	case "promote":
		return promoteProjectSkill(env, catalog, name)
	default: // "remove"
		if strings.EqualFold(strings.TrimSpace(args.Scope), "global") {
			return removeGlobalSkill(env, catalog, name)
		}
		return removeProjectSkill(env, catalog, name)
	}
}

func listSkillsOutput(env ExecEnv) (Output, error) {
	entries := config.DiscoverSkillsWithBuiltins(env.WorkspaceRoot, env.RealHomeDir)
	type skillDTO struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      string `json:"source"`
		Path        string `json:"path"`
	}
	dtos := make([]skillDTO, 0, len(entries))
	for _, e := range entries {
		dtos = append(dtos, skillDTO{Name: e.Name, Description: e.Description, Source: string(e.Source), Path: e.Path})
	}
	raw, err := json.Marshal(map[string]any{"skills": dtos, "total": len(dtos)})
	if err != nil {
		return Output{}, fmt.Errorf("manage_skills marshal list: %w", err)
	}
	return Output{Raw: raw}, nil
}

func readSkillOutput(env ExecEnv, catalog *config.SkillCatalog, rawName string) (Output, error) {
	name := strings.TrimSpace(rawName)
	if name == "" {
		return Output{}, fmt.Errorf("%w: manage_skills read requires name", ErrInvalidArgs)
	}
	var (
		entry config.SkillEntry
		body  string
		err   error
	)
	if catalog != nil {
		entry, body, err = catalog.ReadBody(env.WorkspaceRoot, env.RealHomeDir, name)
	} else {
		entry, body, err = config.ReadSkillBody(env.WorkspaceRoot, env.RealHomeDir, name)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Output{
				ErrorCode: "SKILL_NOT_FOUND",
				Raw:       []byte(fmt.Sprintf("Skill %q was not found in available skills.", name)),
			}, nil
		}
		return Output{}, fmt.Errorf("manage_skills read %q: %w", name, err)
	}
	raw, err := json.Marshal(map[string]any{
		"name":        entry.Name,
		"source":      string(entry.Source),
		"path":        entry.Path,
		"body":        body,
		"truncatable": len(body) > maxLoadedSkillOutputBytes,
	})
	if err != nil {
		return Output{}, fmt.Errorf("manage_skills marshal read: %w", err)
	}
	return Output{Raw: raw}, nil
}

func validateSkillCompose(name, body string) error {
	parsedName, _, err := config.ValidateSkillMarkdown(body)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	if !strings.EqualFold(strings.TrimSpace(parsedName), name) {
		return fmt.Errorf("%w: SKILL.md frontmatter name %q does not match requested name %q", ErrInvalidArgs, parsedName, name)
	}
	return nil
}

func createProjectSkill(env ExecEnv, catalog *config.SkillCatalog, name, body string) (Output, error) {
	if err := validateSkillCompose(name, body); err != nil {
		return Output{}, err
	}
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}
	rel := path.Join(projectSkillRoot, name, "SKILL.md")
	target, err := env.Jail.Resolve(rel, true)
	if err != nil {
		return Output{}, err
	}
	clean, err := ensureParentDirsNoSymlinks(target.Root, target.RelPath)
	if err != nil {
		return Output{}, err
	}
	if _, err := target.Root.Lstat(clean); err == nil {
		return Output{}, fmt.Errorf("%w: skill file %q already exists; use action=update to overwrite", ErrInvalidArgs, clean)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Output{}, fmt.Errorf("manage_skills stat %q: %w", clean, err)
	}
	for _, existing := range config.DiscoverSkills(env.WorkspaceRoot, env.RealHomeDir) {
		if strings.EqualFold(existing.Name, name) {
			return Output{}, fmt.Errorf("%w: skill name %q is already provided by %s (source %s); choose another name or update the existing skill", ErrInvalidArgs, name, existing.Path, existing.Source)
		}
	}
	if err := atomicWriteInRoot(target.Root, clean, []byte(body), 0o644); err != nil {
		return Output{}, err
	}
	return skillMutationOutput(env, catalog, "create", clean, target.Canonical)
}

func updateProjectSkill(env ExecEnv, catalog *config.SkillCatalog, name, body string) (Output, error) {
	if err := validateSkillCompose(name, body); err != nil {
		return Output{}, err
	}
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}
	rel := path.Join(projectSkillRoot, name, "SKILL.md")
	target, err := env.Jail.Resolve(rel, true)
	if err != nil {
		return Output{}, err
	}
	clean, err := ensureParentDirsNoSymlinks(target.Root, target.RelPath)
	if err != nil {
		return Output{}, err
	}
	if _, err := target.Root.Lstat(clean); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Output{}, fmt.Errorf("%w: skill file %q does not exist; use action=create", ErrInvalidArgs, clean)
		}
		return Output{}, fmt.Errorf("manage_skills stat %q: %w", clean, err)
	}
	if err := atomicWriteInRoot(target.Root, clean, []byte(body), 0o644); err != nil {
		return Output{}, err
	}
	return skillMutationOutput(env, catalog, "update", clean, target.Canonical)
}

func promoteProjectSkill(env ExecEnv, catalog *config.SkillCatalog, name string) (Output, error) {
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}
	if strings.TrimSpace(env.RealHomeDir) == "" {
		return Output{}, errors.New("manage_skills promote: RealHomeDir is not set")
	}
	rel := path.Join(projectSkillRoot, name, "SKILL.md")
	target, err := env.Jail.Resolve(rel, true)
	if err != nil {
		return Output{}, err
	}
	srcClean, err := sandbox.VerifyNoSymlinkComponents(target.Root, target.RelPath, false)
	if err != nil {
		return Output{}, err
	}
	data, _, err := readRegularFileInRoot(target.Root, srcClean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Output{
				ErrorCode: "SKILL_NOT_FOUND",
				Raw:       []byte(fmt.Sprintf("Project skill %q was not found at %s.", name, rel)),
			}, nil
		}
		return Output{}, fmt.Errorf("manage_skills promote read %q: %w", rel, err)
	}
	if _, _, err := config.ValidateSkillMarkdown(string(data)); err != nil {
		return Output{}, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	homeRoot, err := os.OpenRoot(env.RealHomeDir)
	if err != nil {
		return Output{}, fmt.Errorf("manage_skills open home root: %w", err)
	}
	defer func() { _ = homeRoot.Close() }()
	destRel := path.Join(userSkillRoot, name, "SKILL.md")
	destClean, err := ensureParentDirsNoSymlinks(homeRoot, destRel)
	if err != nil {
		return Output{}, err
	}
	if err := atomicWriteInRoot(homeRoot, destClean, data, 0o644); err != nil {
		return Output{}, err
	}
	return skillMutationOutput(env, catalog, "promote", destRel, filepath.Join(env.RealHomeDir, destRel))
}

func removeProjectSkill(env ExecEnv, catalog *config.SkillCatalog, name string) (Output, error) {
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}
	rel := path.Join(projectSkillRoot, name, "SKILL.md")
	target, err := env.Jail.Resolve(rel, true)
	if err != nil {
		return Output{}, err
	}
	clean, err := sandbox.VerifyNoSymlinkComponents(target.Root, target.RelPath, false)
	if err != nil {
		return Output{}, err
	}
	if err := target.Root.Remove(clean); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Output{
				ErrorCode: "SKILL_NOT_FOUND",
				Raw:       []byte(fmt.Sprintf("Project skill %q was not found at %s.", name, rel)),
			}, nil
		}
		return Output{}, fmt.Errorf("manage_skills remove %q: %w", rel, err)
	}
	return skillMutationOutput(env, catalog, "remove", clean, target.Canonical)
}

func removeGlobalSkill(env ExecEnv, catalog *config.SkillCatalog, name string) (Output, error) {
	if strings.TrimSpace(env.RealHomeDir) == "" {
		return Output{}, errors.New("manage_skills remove: RealHomeDir is not set")
	}
	homeRoot, err := os.OpenRoot(env.RealHomeDir)
	if err != nil {
		return Output{}, fmt.Errorf("manage_skills open home root: %w", err)
	}
	defer func() { _ = homeRoot.Close() }()
	destRel := path.Join(userSkillRoot, name, "SKILL.md")
	destClean, err := sandbox.VerifyNoSymlinkComponents(homeRoot, destRel, false)
	if err != nil {
		return Output{}, err
	}
	if err := homeRoot.Remove(destClean); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Output{
				ErrorCode: "SKILL_NOT_FOUND",
				Raw:       []byte(fmt.Sprintf("Global skill %q was not found at %s.", name, destRel)),
			}, nil
		}
		return Output{}, fmt.Errorf("manage_skills remove global %q: %w", destRel, err)
	}
	return skillMutationOutput(env, catalog, "remove", destRel, filepath.Join(env.RealHomeDir, destRel))
}

func skillMutationOutput(env ExecEnv, catalog *config.SkillCatalog, action, displayRel, canonical string) (Output, error) {
	summary := reloadSkillCatalog(catalog, env.WorkspaceRoot, env.RealHomeDir)
	if env.OnSkillsReloaded != nil {
		env.OnSkillsReloaded(summary)
	}
	raw, err := json.Marshal(map[string]any{
		"ok":        true,
		"action":    action,
		"path":      displayRel,
		"canonical": canonical,
		"total":     summary.Total,
		"revision":  summary.Revision,
		"added":     summary.Added,
		"updated":   summary.Updated,
		"removed":   summary.Removed,
	})
	if err != nil {
		return Output{}, fmt.Errorf("manage_skills marshal %s: %w", action, err)
	}
	return Output{Raw: raw}, nil
}
