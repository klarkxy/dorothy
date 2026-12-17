package ui

import (
	"net/url"
	"strings"
	"unicode"

	"dorothy/internal/model"
)

// modelDisplayInfo holds human-readable presentation fields derived from an
// ACP ModelOption so users never have to decode raw encoded slugs such as
// "m:minimax:MiniMax-M4:v:thinking" or "m:custom_provider%3Amy-proxy:...".
type modelDisplayInfo struct {
	Title       string
	Subtitle    string
	Badges      []string
	SearchText  string
	SearchPlain string
}

func formatModelOption(m model.ModelOption, agentName string) modelDisplayInfo {
	id := strings.TrimSpace(m.ID)
	name := strings.TrimSpace(m.Name)
	desc := strings.TrimSpace(m.Description)

	if id == "" || strings.EqualFold(id, defaultModelID) {
		sub := "跟随 CLI 配置"
		if strings.TrimSpace(agentName) != "" {
			sub = "跟随 " + strings.TrimSpace(agentName) + " 配置"
		}
		return buildModelSearch(modelDisplayInfo{
			Title:    "CLI 默认",
			Subtitle: sub,
		}, id, name, desc)
	}

	decodedID := unescapeModelSlug(id)
	provider, slugModel, variant := parseStructuredModelID(decodedID)

	title := name
	if title == "" || strings.EqualFold(title, id) || strings.EqualFold(title, decodedID) || strings.HasPrefix(title, "m:") {
		if slugModel != "" {
			title = slugModel
		} else {
			title = lastSlashSegment(decodedID)
		}
	}

	// Detect thinking / reasoning variant either from structured ID or from
	// "Name · thinking" / "Name (thinking)" naming conventions, and promote it
	// to a clean badge so the title stays short and clear.
	hasThinking := false
	lowerVariant := strings.ToLower(variant)
	if lowerVariant == "thinking" || lowerVariant == "reasoning" || lowerVariant == "think" {
		hasThinking = true
	}
	if cleaned, found := stripThinkingSuffix(title); found {
		title = cleaned
		hasThinking = true
	}

	var badges []string
	if hasThinking {
		badges = append(badges, "深度思考")
	} else if variant != "" && !strings.EqualFold(variant, "default") {
		badges = append(badges, variant)
	}

	// Build an intuitive subtitle: prefer explicit CLI description, else a
	// humanized provider/channel label instead of raw encoded IDs.
	subtitle := desc
	if subtitle == "" {
		subtitle = humanizeProviderLabel(provider)
	}

	if title == "" {
		title = decodedID
	}

	return buildModelSearch(modelDisplayInfo{
		Title:    title,
		Subtitle: subtitle,
		Badges:   badges,
	}, id, decodedID, name, desc, provider, slugModel, variant)
}

func buildModelSearch(info modelDisplayInfo, extras ...string) modelDisplayInfo {
	parts := make([]string, 0, len(extras)+len(info.Badges)+2)
	parts = append(parts, info.Title, info.Subtitle)
	parts = append(parts, info.Badges...)
	parts = append(parts, extras...)
	joined := strings.ToLower(strings.Join(parts, " "))
	info.SearchText = joined
	info.SearchPlain = stripSearchSeparators(joined)
	return info
}

func matchesModelQuery(info modelDisplayInfo, query string) bool {
	q := strings.TrimSpace(strings.ToLower(query))
	if q == "" {
		return true
	}
	tokens := strings.Fields(q)
	for _, tok := range tokens {
		plainTok := stripSearchSeparators(tok)
		if strings.Contains(info.SearchText, tok) {
			continue
		}
		if plainTok != "" && strings.Contains(info.SearchPlain, plainTok) {
			continue
		}
		return false
	}
	return true
}

func stripSearchSeparators(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func unescapeModelSlug(raw string) string {
	if !strings.Contains(raw, "%") {
		return raw
	}
	if decoded, err := url.PathUnescape(raw); err == nil && decoded != "" {
		return decoded
	}
	return raw
}

// parseStructuredModelID parses common ACP model ID encodings:
//   - "m:<provider>:<model>:v:<variant>"
//   - "m:custom_provider:<channel>:<model>:v:<variant>"
//   - "provider/group/model" or "provider/model"
func parseStructuredModelID(decoded string) (provider, modelName, variant string) {
	if strings.HasPrefix(decoded, "m:") {
		rest := decoded[2:]
		if idx := strings.LastIndex(rest, ":v:"); idx >= 0 {
			variant = strings.TrimSpace(rest[idx+3:])
			rest = rest[:idx]
		}
		// Split remaining into provider + model.
		if strings.HasPrefix(rest, "custom_provider:") {
			afterCustom := rest[len("custom_provider:"):]
			if idx := strings.LastIndex(afterCustom, ":"); idx >= 0 {
				provider = "custom_provider:" + strings.TrimSpace(afterCustom[:idx])
				modelName = strings.TrimSpace(afterCustom[idx+1:])
			} else {
				provider = "custom_provider"
				modelName = strings.TrimSpace(afterCustom)
			}
			return provider, modelName, variant
		}
		if idx := strings.Index(rest, ":"); idx >= 0 {
			provider = strings.TrimSpace(rest[:idx])
			modelName = strings.TrimSpace(rest[idx+1:])
			return provider, modelName, variant
		}
		return "", strings.TrimSpace(rest), variant
	}

	if idx := strings.LastIndex(decoded, "/"); idx >= 0 && idx+1 < len(decoded) {
		provider = strings.TrimSpace(decoded[:idx])
		modelName = strings.TrimSpace(decoded[idx+1:])
		return provider, modelName, ""
	}
	return "", strings.TrimSpace(decoded), ""
}

func stripThinkingSuffix(name string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	lower := strings.ToLower(trimmed)
	for _, sep := range []string{" · thinking", " - thinking", " (thinking)", "·thinking", "/thinking"} {
		if strings.HasSuffix(lower, sep) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(sep)]), true
		}
	}
	return trimmed, false
}

func humanizeProviderLabel(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(p), "custom_provider:") {
		ch := strings.TrimSpace(p[len("custom_provider:"):])
		if ch == "" {
			return "自定义渠道"
		}
		return "自定义 · " + ch
	}
	if strings.EqualFold(p, "custom_provider") {
		return "自定义渠道"
	}
	// Collapse "remote-magpie/group" -> "remote-magpie" when the trailing segment is generic.
	if parts := strings.Split(p, "/"); len(parts) > 1 {
		last := strings.ToLower(strings.TrimSpace(parts[len(parts)-1]))
		if last == "group" || last == "models" || last == "default" {
			p = strings.Join(parts[:len(parts)-1], "/")
		}
	}
	switch strings.ToLower(p) {
	case "minimax":
		return "MiniMax 官方"
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "google", "gemini":
		return "Google"
	case "deepseek":
		return "DeepSeek"
	case "openrouter":
		return "OpenRouter"
	case "github", "copilot":
		return "GitHub"
	default:
		return p
	}
}

func lastSlashSegment(s string) string {
	if idx := strings.LastIndex(s, "/"); idx >= 0 && idx+1 < len(s) {
		return s[idx+1:]
	}
	return s
}
