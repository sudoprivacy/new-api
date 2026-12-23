// sudoapi: Advertise Thinking modes for enrolled SDK routes.

package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoutedClaudeThinkingModeRequiresEveryCandidate(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	const name = "claude-opus-5"
	for id, group := range map[int]string{421: "sdk", 422: "sdk", 423: "other"} {
		createChannelSelectAutoGroupsChannel(t, db, id, group, name)
	}
	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{421, 422, 423}).
		Updates(map[string]any{"type": constant.ChannelTypeAnthropic, "base_url": "https://sdk-fixture.invalid"}).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 421).Update("priority", 200).Error)

	previous := claudeConversationSubjects
	t.Cleanup(func() { claudeConversationSubjects = previous })
	claudeConversationSubjects = nil
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"sdk"}))
	claudeConversationSubjects = &claudeConversationFederation{channels: map[int]bool{421: true}}
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"sdk"}), "include the fallback route")
	claudeConversationSubjects.channels[422] = true
	assert.Equal(t, "adaptive", RoutedClaudeThinkingMode(name, []string{"sdk"}))
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"sdk", "other"}))
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"elsewhere"}))
	assert.Empty(t, RoutedClaudeThinkingMode("claude-opus-5-5", []string{"sdk"}))

	fallback := db.Model(&model.Channel{}).Where("id = ?", 422)
	require.NoError(t, fallback.Update("base_url", "http://sdk-fixture.invalid").Error)
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"sdk"}))
	require.NoError(t, fallback.Updates(map[string]any{"base_url": "https://sdk-fixture.invalid",
		"model_mapping": `{"claude-opus-5":"other-model"}`}).Error)
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"sdk"}))
	require.NoError(t, fallback.Update("status", common.ChannelStatusManuallyDisabled).Error)
	assert.Equal(t, "adaptive", RoutedClaudeThinkingMode(name, []string{"sdk"}))
}

func TestRoutedClaude56ThinkingMode(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	const name = "claude-opus-5-6"
	createChannelSelectAutoGroupsChannel(t, db, 451, "native", name)
	createChannelSelectAutoGroupsChannel(t, db, 452, "native", name)
	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{451, 452}).
		Updates(map[string]any{"type": constant.ChannelTypeAnthropic, "base_url": "https://sdk-fixture.invalid"}).Error)
	assert.Equal(t, "adaptive_always", RoutedClaudeThinkingMode(name, []string{"native"}))
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 452).
		Update("model_mapping", `{"claude-opus-5-6":"other-model"}`).Error)
	assert.Empty(t, RoutedClaudeThinkingMode(name, []string{"native"}))
}
