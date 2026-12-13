// sudoapi: Dashboard session idle expiry.

package service

import (
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestLoginSessionIdleExpiryReclaimsCapacityAndPreservesRecentActivity(t *testing.T) {
	useTestSessionSecret(t)
	user := setupAuthSessionTestDB(t)
	server, _, _, _ := useIndependentAuthSessionRedis(t)
	previousTimeout := common.UserSessionIdleTimeoutSeconds
	const timeout = int64(7 * 24 * 60 * 60)
	common.UserSessionIdleTimeoutSeconds = timeout
	t.Cleanup(func() { common.UserSessionIdleTimeoutSeconds = previousTimeout })
	common.UserSessionActiveLimit = 1

	bundle, err := CreateLoginSession(user.Id, "password", "", "")
	require.NoError(t, err)
	identity, err := ParseAccessToken(bundle.AccessToken)
	require.NoError(t, err)
	key := cachedLoginSessionKey(t, server)
	idleSince := time.Now().Unix() - timeout
	server.HSet(key, "LastActiveAt", strconv.FormatInt(idleSince, 10))

	// The enforcing node may have cached an old timestamp just before another
	// node refreshed the session. The current database timestamp takes precedence.
	active, _, err := ValidateLoginSession(identity)
	require.NoError(t, err)
	require.Greater(t, active.LastActiveAt, idleSince)
	_, err = CreateLoginSession(user.Id, "password", "", "")
	require.ErrorIs(t, err, model.ErrUserSessionLimit)

	// Model a full idle period by aging both observations, while the absolute
	// login expiry and freshly issued bearer remain valid.
	require.NoError(t, model.DB.Model(&model.UserSession{}).Where("sid = ?", bundle.Session.SID).
		Update("last_active_at", idleSince).Error)
	server.HSet(key, "LastActiveAt", strconv.FormatInt(idleSince, 10))
	_, _, err = ValidateLoginSession(identity)
	require.ErrorIs(t, err, ErrLoginSessionRevoked)
	_, _, err = RefreshLoginSession(bundle.RefreshToken, identity.SessionID, "", "")
	require.ErrorIs(t, err, ErrLoginSessionRevoked)
	_, err = model.RotateUserSessionRefresh(user.Id, identity.SessionID, "presented", "replacement", time.Now().Unix(), RefreshReplayWindow)
	require.ErrorIs(t, err, model.ErrUserSessionInactive)
	sessions, err := ListLoginSessions(user.Id, identity.SessionID)
	require.NoError(t, err)
	require.Empty(t, sessions)

	replacement, err := CreateLoginSession(user.Id, "password", "", "")
	require.NoError(t, err)
	refreshed, _, err := RefreshLoginSession(replacement.RefreshToken, replacement.Session.SID, "", "")
	require.NoError(t, err)
	require.Equal(t, replacement.Session.SID, refreshed.Session.SID)
	sessions, err = ListLoginSessions(user.Id, replacement.Session.SID)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.Equal(t, replacement.Session.SID, sessions[0].SID)
}
