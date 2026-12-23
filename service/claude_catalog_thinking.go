// sudoapi: Advertise Thinking modes for enrolled SDK routes.

package service

import (
	"net/url"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
)

// RoutedClaudeThinkingMode describes the Messages contract that every eligible
// enrolled route can preserve. Other routes retain their catalog defaults.
func RoutedClaudeThinkingMode(modelName string, groups []string) string {
	federation := claudeConversationSubjects
	mode := "adaptive"
	switch modelName {
	case "claude-opus-5-6", "claude-sonnet-5-6":
		// These canonical model IDs require adaptive thinking on the Messages API.
		mode = "adaptive_always"
	case "claude-opus-5":
		// The older Opus 5 behavior depends on the enrolled SDK route.
		if federation == nil {
			return ""
		}
	default:
		return ""
	}
	// SDK 0.3.332 / CC 2.1.332 sends adaptive thinking for Opus 5 even
	// when given a fixed budget. This has been verified on its Messages wire.
	if len(groups) == 0 {
		return ""
	}
	channels, err := model.CatalogModelRoutes(modelName, groups)
	if err != nil || len(channels) == 0 {
		return ""
	}
	for _, channel := range channels {
		if !constant.IsClaudeChannelType(channel.Type) || (mode == "adaptive" && !federation.signsAllSessions(channel.Id)) {
			return ""
		}
		base, err := url.Parse(channel.GetBaseURL())
		if err != nil || base.Scheme != "https" || base.Host == "" {
			return ""
		}
		if mapping := channel.GetModelMapping(); mapping != "" {
			var names map[string]string
			if err := common.UnmarshalJsonStr(mapping, &names); err != nil {
				return ""
			}
			if name := names[modelName]; name != "" && name != modelName {
				return ""
			}
		}
	}
	return mode
}
