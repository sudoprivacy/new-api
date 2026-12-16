// sudoapi: Dashboard session idle expiry.

package model

import (
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

func sessionIdleAt(lastActive, now int64) bool {
	timeout := common.UserSessionIdleTimeoutSeconds
	return timeout > 0 && lastActive <= now-timeout
}

func withUserSessionActivity(db *gorm.DB, now int64) *gorm.DB {
	if timeout := common.UserSessionIdleTimeoutSeconds; timeout > 0 {
		return db.Where("last_active_at > ?", now-timeout)
	}
	return db
}
