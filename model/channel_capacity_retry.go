// sudoapi: Fail over explicit pre-inference capacity failures within authorized channels.

package model

import (
	"slices"

	"gorm.io/gorm"
)

// ChannelCandidates narrows an existing group/model selection for one request.
type ChannelCandidates struct {
	Only     []int
	Excluded []int
}

func (scope ChannelCandidates) narrowed() bool {
	return len(scope.Only) != 0 || len(scope.Excluded) != 0
}

// Keep the cached candidate slice immutable; it is shared by concurrent requests.
func (scope ChannelCandidates) filter(channels []int) []int {
	if !scope.narrowed() {
		return channels
	}
	remaining := make([]int, 0, len(channels))
	for _, id := range channels {
		if len(scope.Only) != 0 && !slices.Contains(scope.Only, id) {
			continue
		}
		if !slices.Contains(scope.Excluded, id) {
			remaining = append(remaining, id)
		}
	}
	return remaining
}

func (scope ChannelCandidates) eligibleQuery(group, model string) *gorm.DB {
	query := DB.Model(&Ability{}).Where(map[string]any{"group": group, "model": model, "enabled": true})
	if len(scope.Only) != 0 {
		query = query.Where("channel_id IN ?", scope.Only)
	}
	if len(scope.Excluded) != 0 {
		query = query.Where("channel_id NOT IN ?", scope.Excluded)
	}
	return query
}
