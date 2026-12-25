// sudoapi: Make model lookup use the caller's model catalog.

package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelayModelLookupMatchesTokenCatalog(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}))
	selfUse := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = true
	t.Cleanup(func() { operation_setting.SelfUseModeEnabled = selfUse })

	const enabledModel = "claude-fixture-configured-model"
	const excludedByKey = "gpt-4o"
	const excludedByGroup = "claude-sonnet-4-6"
	const key = "catalogvisibilityfixturekey"
	user := model.User{
		Username: "catalog-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId: user.Id, Key: key, Status: common.TokenStatusEnabled,
		ExpiredTime: -1, UnlimitedQuota: true, Group: "default",
		ModelLimitsEnabled: true, ModelLimits: enabledModel + "," + excludedByGroup,
	}).Error)
	channel := model.Channel{
		Name: "catalog fixture", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled,
		Group: "default", Models: enabledModel + "," + excludedByKey,
	}
	require.NoError(t, model.DB.Create(&channel).Error)
	require.NoError(t, model.DB.Create(&[]model.Ability{
		{Group: "default", Model: enabledModel, ChannelId: channel.Id, Enabled: true},
		{Group: "default", Model: excludedByKey, ChannelId: channel.Id, Enabled: true},
		{Group: "vip", Model: excludedByGroup, ChannelId: channel.Id, Enabled: true},
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	for _, tc := range []struct {
		name      string
		anthropic bool
		errorType string
	}{
		{name: "OpenAI", errorType: "invalid_request_error"},
		{name: "Anthropic", anthropic: true, errorType: "not_found_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			get := func(path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if tc.anthropic {
					req.Header.Set("x-api-key", "sk-"+key)
					req.Header.Set("anthropic-version", "2023-06-01")
				} else {
					req.Header.Set("Authorization", "Bearer sk-"+key)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				return rec
			}

			list := get("/v1/models")
			require.Equal(t, http.StatusOK, list.Code, list.Body.String())
			var catalog struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, common.Unmarshal(list.Body.Bytes(), &catalog))
			require.Len(t, catalog.Data, 1)
			require.Equal(t, enabledModel, catalog.Data[0]["id"])

			modelResponse := get("/v1/models/" + enabledModel)
			require.Equal(t, http.StatusOK, modelResponse.Code, modelResponse.Body.String())
			var entry map[string]any
			require.NoError(t, common.Unmarshal(modelResponse.Body.Bytes(), &entry))
			assert.Equal(t, catalog.Data[0], entry)

			for _, hidden := range []string{excludedByKey, excludedByGroup, "unknown-fixture-model"} {
				missing := get("/v1/models/" + hidden)
				assert.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
				var response struct {
					Type  string `json:"type"`
					Error struct {
						Type string `json:"type"`
						Code string `json:"code"`
					} `json:"error"`
				}
				require.NoError(t, common.Unmarshal(missing.Body.Bytes(), &response))
				assert.Equal(t, tc.errorType, response.Error.Type)
				if tc.anthropic {
					assert.Equal(t, "error", response.Type)
				} else {
					assert.Equal(t, "model_not_found", response.Error.Code)
				}
			}
		})
	}
}
