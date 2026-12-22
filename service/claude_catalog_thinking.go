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
	// SDK 0.3.332 / CC 2.1.332 sends adaptive thinking for Opus 5 even
	// when given a fixed budget. This has been verified on its Messages wire.
	if federation == nil || modelName != "claude-opus-5" || len(groups) == 0 {
		return ""
	}
	channels, err := model.CatalogModelRoutes(modelName, groups)
	if err != nil || len(channels) == 0 {
		return ""
	}
	for _, channel := range channels {
		if !federation.signsAllSessions(channel.Id) || channel.Type != constant.ChannelTypeAnthropic {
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
	return "adaptive"
}
