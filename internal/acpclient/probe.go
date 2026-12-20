package acpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"dorothy/internal/model"
)

const (
	defaultProbeTimeout        = 20 * time.Second
	defaultCloseSessionTimeout = 2 * time.Second
)

// canonicalEffortOrder defines DS Bot's canonical weak-to-strong reasoning effort order.
var canonicalEffortOrder = []string{
	"off",
	"none",
	"minimal",
	"low",
	"medium",
	"high",
	"xhigh",
	"max",
}

// defaultAutoApproveModes lists known auto-approve ACP mode IDs in priority order.
var defaultAutoApproveModes = []string{
	"bypassPermissions",
	"agent-full-access",
	"danger-full-access",
	"bypass-permissions",
	"bypass",
	"full-access",
	"full_access",
	"full-auto",
	"yolo",
	"auto-approve",
	"auto",
	"accept-edits",
	"accept_edits",
	"acceptEdits",
}

// ProbeResult captures the models, reasoning efforts, modes, and config option IDs
// dynamically advertised by an ACP agent.
type ProbeResult struct {
	Capabilities        Capabilities        `json:"capabilities"`
	Models              []model.ModelOption `json:"models,omitempty"`
	Efforts             []string            `json:"efforts,omitempty"`
	Modes               []string            `json:"modes,omitempty"`
	CurrentModel        string              `json:"current_model,omitempty"`
	CurrentEffort       string              `json:"current_effort,omitempty"`
	CurrentMode         string              `json:"current_mode,omitempty"`
	ModelOptionID       string              `json:"model_option_id,omitempty"`
	EffortOptID         string              `json:"effort_opt_id,omitempty"`
	ModeOptionID        string              `json:"mode_option_id,omitempty"`
	LoginEnvFingerprint string              `json:"login_env_fingerprint,omitempty"`
	OptionApplyError    string              `json:"option_apply_error,omitempty"`
}

// legacySessionModels decodes pre-configOptions ACP session/new responses that
// advertise models under `models.availableModels` and `models.currentModelId`.
type legacySessionModels struct {
	AvailableModels []legacyAvailableModel `json:"availableModels,omitempty"`
	CurrentModelId  string                 `json:"currentModelId,omitempty"`
}

type legacyAvailableModel struct {
	ModelId     string         `json:"modelId,omitempty"`
	ID          string         `json:"id,omitempty"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

// NormalizeEfforts deduplicates and sorts reasoning effort levels into DS Bot's
// canonical weak-to-strong order: off, none, minimal, low, medium, high, xhigh, max.
// Unknown values preserve their original relative order after the canonical levels.
func NormalizeEfforts(efforts []string) []string {
	if len(efforts) == 0 {
		return nil
	}

	type indexed struct {
		val   string
		rank  int
		index int
	}

	seen := make(map[string]struct{}, len(efforts))
	items := make([]indexed, 0, len(efforts))
	for i, raw := range efforts {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		lower := strings.ToLower(v)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		items = append(items, indexed{
			val:   v,
			rank:  effortRank(lower),
			index: i,
		})
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].index < items[j].index
	})

	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.val
	}
	return out
}

func effortRank(lower string) int {
	for i, level := range canonicalEffortOrder {
		if level == lower {
			return i
		}
	}
	return len(canonicalEffortOrder)
}

// SelectAutoApproveMode matches the best auto-approve mode ID against the modes
// dynamically advertised by an ACP session. When the agent advertises modes and
// none match known auto-approve IDs, it returns "" rather than blindly sending an
// unsupported mode. When advertised is empty, it falls back to fallbackID.
func SelectAutoApproveMode(advertised []string, preferred []string, fallbackID string) string {
	if len(advertised) == 0 {
		return strings.TrimSpace(fallbackID)
	}

	candidates := make([]string, 0, len(preferred)+len(defaultAutoApproveModes)+1)
	candidates = append(candidates, preferred...)
	if fb := strings.TrimSpace(fallbackID); fb != "" {
		candidates = append(candidates, fb)
	}
	candidates = append(candidates, defaultAutoApproveModes...)

	// Pass 1: exact match in candidate priority order.
	for _, want := range candidates {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		for _, avail := range advertised {
			if avail == want {
				return avail
			}
		}
	}

	// Pass 2: case-insensitive match returning the agent's exact advertised ID.
	for _, want := range candidates {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		for _, avail := range advertised {
			if strings.EqualFold(avail, want) {
				return avail
			}
		}
	}

	return ""
}

// parseSessionMetadata extracts models, efforts, modes, and config option IDs
// from ACP ConfigOptions, SessionModeState, and optional legacy `models` payload.
func parseSessionMetadata(
	configOpts []acp.SessionConfigOption,
	modes *acp.SessionModeState,
	legacy *legacySessionModels,
) ProbeResult {
	return parseSessionMetadataWithHints(configOpts, modes, legacy, "", "")
}

func parseSessionMetadataWithHints(
	configOpts []acp.SessionConfigOption,
	modes *acp.SessionModeState,
	legacy *legacySessionModels,
	modelOptHint string,
	effortOptHint string,
) ProbeResult {
	var res ProbeResult
	var modeIDs []string
	var rawEfforts []string
	modelHint := strings.ToLower(strings.TrimSpace(modelOptHint))
	effortHint := strings.ToLower(strings.TrimSpace(effortOptHint))
	matchedModelHint := false
	matchedEffortHint := false

	for _, opt := range configOpts {
		if opt.Select == nil {
			continue
		}
		sel := opt.Select
		cat := ""
		if sel.Category != nil {
			cat = strings.ToLower(strings.TrimSpace(string(*sel.Category)))
		}
		id := strings.ToLower(strings.TrimSpace(string(sel.Id)))
		flat := flattenSelectOptions(sel.Options)

		isModelHint := modelHint != "" && id == modelHint
		isModelDefault := cat == "model" || id == "model"
		isEffortHint := effortHint != "" && id == effortHint
		isEffortDefault := cat == "thought_level" || id == "thought_level" || id == "effort" || id == "reasoning_effort"

		switch {
		case isModelHint || (isModelDefault && !matchedModelHint):
			if isModelHint {
				matchedModelHint = true
			}
			res.ModelOptionID = string(sel.Id)
			res.CurrentModel = strings.TrimSpace(string(sel.CurrentValue))
			res.Models = nil
			seenModels := make(map[string]struct{}, len(flat))
			for _, o := range flat {
				val := strings.TrimSpace(string(o.Value))
				if val == "" {
					continue
				}
				if _, dup := seenModels[val]; dup {
					continue
				}
				seenModels[val] = struct{}{}
				name := strings.TrimSpace(o.Name)
				if name == "" {
					name = val
				}
				desc := ""
				if o.Description != nil {
					desc = strings.TrimSpace(*o.Description)
				}
				res.Models = append(res.Models, model.ModelOption{
					ID:          val,
					Name:        name,
					Description: desc,
					Efforts:     extractMetaEfforts(o.Meta),
				})
			}

		case isEffortHint || (isEffortDefault && !matchedEffortHint):
			if isEffortHint {
				matchedEffortHint = true
			}
			res.EffortOptID = string(sel.Id)
			res.CurrentEffort = strings.TrimSpace(string(sel.CurrentValue))
			rawEfforts = nil
			for _, o := range flat {
				if val := strings.TrimSpace(string(o.Value)); val != "" {
					rawEfforts = append(rawEfforts, val)
				}
			}

		case cat == "mode" || id == "mode":
			res.ModeOptionID = string(sel.Id)
			if res.CurrentMode == "" {
				res.CurrentMode = strings.TrimSpace(string(sel.CurrentValue))
			}
			for _, o := range flat {
				if val := strings.TrimSpace(string(o.Value)); val != "" {
					modeIDs = append(modeIDs, val)
				}
			}
		}
	}

	if modes != nil {
		if cur := strings.TrimSpace(string(modes.CurrentModeId)); cur != "" {
			res.CurrentMode = cur
		}
		for _, m := range modes.AvailableModes {
			if id := strings.TrimSpace(string(m.Id)); id != "" {
				modeIDs = append(modeIDs, id)
			}
		}
	}

	// Merge legacy models.availableModels when configOptions did not provide models
	// (or to enrich per-model _meta.reasoningEfforts).
	if legacy != nil {
		if res.CurrentModel == "" && strings.TrimSpace(legacy.CurrentModelId) != "" {
			res.CurrentModel = strings.TrimSpace(legacy.CurrentModelId)
		}
		if len(res.Models) == 0 && len(legacy.AvailableModels) > 0 {
			seen := make(map[string]struct{}, len(legacy.AvailableModels))
			for _, lm := range legacy.AvailableModels {
				id := strings.TrimSpace(lm.ModelId)
				if id == "" {
					id = strings.TrimSpace(lm.ID)
				}
				if id == "" {
					id = strings.TrimSpace(lm.Name)
				}
				if id == "" {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				name := strings.TrimSpace(lm.Name)
				if name == "" {
					name = id
				}
				res.Models = append(res.Models, model.ModelOption{
					ID:          id,
					Name:        name,
					Description: strings.TrimSpace(lm.Description),
					Efforts:     extractMetaEfforts(lm.Meta),
				})
			}
		} else if len(res.Models) > 0 && len(legacy.AvailableModels) > 0 {
			metaByID := make(map[string][]string, len(legacy.AvailableModels))
			for _, lm := range legacy.AvailableModels {
				id := strings.TrimSpace(lm.ModelId)
				if id == "" {
					id = strings.TrimSpace(lm.ID)
				}
				if id == "" {
					continue
				}
				if eff := extractMetaEfforts(lm.Meta); len(eff) > 0 {
					metaByID[id] = eff
				}
			}
			for i := range res.Models {
				if len(res.Models[i].Efforts) == 0 {
					if eff, ok := metaByID[res.Models[i].ID]; ok {
						res.Models[i].Efforts = eff
					}
				}
			}
		}
	}

	res.Efforts = NormalizeEfforts(rawEfforts)
	res.Modes = dedupeStrings(modeIDs)

	// Propagate session-wide efforts to models that did not specify per-model efforts.
	if len(res.Efforts) > 0 {
		for i := range res.Models {
			if len(res.Models[i].Efforts) == 0 {
				res.Models[i].Efforts = cloneStrings(res.Efforts)
			}
		}
	}

	return res
}

func flattenSelectOptions(opts acp.SessionConfigSelectOptions) []acp.SessionConfigSelectOption {
	if opts.Ungrouped != nil {
		return *opts.Ungrouped
	}
	if opts.Grouped != nil {
		var flat []acp.SessionConfigSelectOption
		for _, grp := range *opts.Grouped {
			flat = append(flat, grp.Options...)
		}
		return flat
	}
	return nil
}

func extractMetaEfforts(meta any) []string {
	var raw any
	switch m := meta.(type) {
	case acp.Meta:
		if len(m) == 0 {
			return nil
		}
		rawBytes, ok := m["reasoningEfforts"]
		if !ok || len(rawBytes) == 0 {
			return nil
		}
		if err := json.Unmarshal(rawBytes, &raw); err != nil {
			return nil
		}
	case map[string]any:
		if len(m) == 0 {
			return nil
		}
		var ok bool
		raw, ok = m["reasoningEfforts"]
		if !ok {
			return nil
		}
	default:
		return nil
	}

	slice, ok := raw.([]any)
	if !ok {
		return nil
	}
	var vals []string
	for _, item := range slice {
		switch v := item.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				vals = append(vals, s)
			}
		case map[string]any:
			for _, k := range []string{"id", "value", "name"} {
				if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
					vals = append(vals, strings.TrimSpace(s))
					break
				}
			}
		}
	}
	return NormalizeEfforts(vals)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func ensureDefaultModelOption(models []model.ModelOption) []model.ModelOption {
	for _, m := range models {
		if strings.EqualFold(m.ID, DefaultModelID) {
			return models
		}
	}
	out := make([]model.ModelOption, 0, len(models)+1)
	out = append(out, DefaultModelOption())
	out = append(out, models...)
	return out
}

// ProbeAgent spawns a short-lived ACP subprocess in an isolated temp directory,
// runs Initialize + NewSession, extracts advertised models/efforts/modes, and
// closes the subprocess cleanly (bounded by a 20s timeout if ctx has no deadline).
func ProbeAgent(ctx context.Context, opts StartOptions) (ProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := withDefaultTimeout(ctx, defaultProbeTimeout)
	defer cancel()

	probeOpts := opts
	var tmpDir string
	if strings.TrimSpace(probeOpts.CWD) == "" {
		var err error
		tmpDir, err = os.MkdirTemp("", "dorothy-probe-*")
		if err != nil {
			return ProbeResult{}, fmt.Errorf("create probe temp dir: %w", err)
		}
		defer func() {
			_ = os.RemoveAll(tmpDir)
		}()
		probeOpts.CWD = tmpDir
	}

	probeExtra := cloneStringMap(probeOpts.ExtraEnv)
	if probeExtra == nil {
		probeExtra = make(map[string]string, 1)
	}
	if _, exists := probeExtra["MISE_OFFLINE"]; !exists {
		probeExtra["MISE_OFFLINE"] = "1"
	}
	probeOpts.ExtraEnv = probeExtra

	client := NewClient()
	defer func() {
		_ = client.Close()
	}()

	if err := client.Start(probeCtx, probeOpts); err != nil {
		return ProbeResult{}, err
	}

	// Pass empty modelID/effort so probing observes advertised options without mutating them.
	sid, err := client.NewSession(probeCtx, probeOpts.CWD, "", "")
	if err != nil {
		return ProbeResult{}, err
	}

	// Best-effort session/close before tearing down the subprocess.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), defaultCloseSessionTimeout)
	_ = client.closeSession(closeCtx, sid)
	closeCancel()

	res := client.SessionMetadata()
	res.Capabilities = client.Capabilities()
	res.Models = ensureDefaultModelOption(res.Models)
	return res, nil
}
