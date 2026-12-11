// sudoapi: Advertise Thinking modes for enrolled SDK routes.

package model

import (
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm/clause"
)

// CatalogModelRoutes returns the enabled routes, including lower priorities
// that can serve a retry. It selects only metadata needed by the catalog.
func CatalogModelRoutes(modelName string, groups []string) ([]Channel, error) {
	var channels []Channel
	err := DB.Table("abilities").
		Joins("JOIN channels ON abilities.channel_id = channels.id").
		Where("abilities.model = ? AND abilities.enabled = ? AND channels.status = ?",
			modelName, true, common.ChannelStatusEnabled).
		Where("? IN ?", clause.Column{Table: "abilities", Name: "group"}, groups).
		Distinct("channels.id", "channels.type", "channels.base_url", "channels.model_mapping").
		Scan(&channels).Error
	return channels, err
}
