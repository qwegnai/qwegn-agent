package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

var (
	recommendedPrefixRe = regexp.MustCompile(`(?i)^\s*(?:\(\s*recommended\b[^)]*\)|\[\s*recommended\b[^\]]*\]|recommended(?:\s*:\s*|\s+[-–—]\s+))\s*`)
	recommendedSuffixRe = regexp.MustCompile(`(?i)\s*(?:\(\s*recommended\b[^)]*\)|\[\s*recommended\b[^\]]*\])\s*$`)
)

const (
	maxQuestionLen     = 2000
	maxQuestionOptions = 8
	maxOptionLen       = 400
)

type askUserArgs struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	AllowFreeform *bool    `json:"allow_freeform"`
}

func askUserToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "ask_user",
			Description: "Pause and ask the user a structured question with optional quick-pick choices. Put the recommended choice first (prefixed with '(Recommended)'); the UI labels choices A, B, C... and appends freeform text entry last under the next letter.",
			Parameters:  json.RawMessage(`{"type":"object","required":["question"],"properties":{"question":{"type":"string","description":"Concise question to show the user"},"options":{"type":"array","maxItems":8,"items":{"type":"string"},"description":"Optional quick-pick choices without letter prefixes or an 'Other'/custom-text choice. Put the recommended choice first prefixed with '(Recommended)'."},"allow_freeform":{"type":"boolean","description":"Whether the user may type a custom text reply as the last lettered entry (default true)"}},"additionalProperties":false}`),
		},
	}
}

func newAskUserTool() Tool {
	return &builtinTool{
		name:     "ask_user",
		mutating: false,
		def:      askUserToolDef(),
		fn:       executeAskUser,
	}
}

func executeAskUser(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args askUserArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}

	question := strings.TrimSpace(args.Question)
	qLen := utf8.RuneCountInString(question)
	if qLen == 0 || qLen > maxQuestionLen {
		return Output{}, fmt.Errorf("%w: question must be 1..%d characters", ErrInvalidArgs, maxQuestionLen)
	}

	options, err := normalizeAskOptions(args.Options)
	if err != nil {
		return Output{}, err
	}

	allowFreeform := true
	if args.AllowFreeform != nil {
		allowFreeform = *args.AllowFreeform
	}
	if len(options) == 0 {
		allowFreeform = true
	}

	if env.AskUser == nil {
		return Output{}, fmt.Errorf("ask_user: interactive question handler unavailable in this environment")
	}

	req := AskUserRequest{
		Question:      question,
		Options:       options,
		AllowFreeform: allowFreeform,
	}
	resp, err := env.AskUser(ctx, req)
	if err != nil {
		return Output{}, err
	}

	payload, err := json.Marshal(map[string]any{
		"question":        req.Question,
		"answer":          resp.Answer,
		"selected_option": resp.SelectedOption,
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: payload}, nil
}

func normalizeAskOptions(raw []string) ([]string, error) {
	if len(raw) > maxQuestionOptions {
		return nil, fmt.Errorf("%w: at most %d options allowed", ErrInvalidArgs, maxQuestionOptions)
	}
	options := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, rawOpt := range raw {
		opt := strings.TrimSpace(rawOpt)
		if opt == "" {
			continue
		}
		if utf8.RuneCountInString(opt) > maxOptionLen {
			return nil, fmt.Errorf("%w: option[%d] exceeds %d characters", ErrInvalidArgs, i, maxOptionLen)
		}
		if _, dup := seen[opt]; !dup {
			seen[opt] = struct{}{}
			options = append(options, opt)
		}
	}
	slices.SortStableFunc(options, func(a, b string) int {
		aRec := isRecommendedOption(a)
		bRec := isRecommendedOption(b)
		switch {
		case aRec == bRec:
			return 0
		case aRec:
			return -1
		default:
			return 1
		}
	})
	return options, nil
}

func isRecommendedOption(opt string) bool {
	return recommendedPrefixRe.MatchString(opt) || recommendedSuffixRe.MatchString(opt)
}
