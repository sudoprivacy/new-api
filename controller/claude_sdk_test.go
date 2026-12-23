// sudoapi: Claude SDK channel compatibility.

package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

func TestClaudeSDKDiscoveryAndProbe(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.Option{}))
	user := model.User{Username: "sdk-probe", Group: "default", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	previous := ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previous)) })
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-sonnet-4-6":1.5}`))
	service.InitHttpClient()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "sdk-fixture", r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-sonnet-4-6"}]}`)
			return
		}
		assert.Equal(t, "/v1/messages", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, int64(128), gjson.GetBytes(body, "max_tokens").Int())
		session := gjson.Get(gjson.GetBytes(body, "metadata.user_id").String(), "session_id").String()
		assert.NotEmpty(t, session)
		assert.Equal(t, session, r.Header.Get("X-Session-ID"))
		_, _ = io.WriteString(w, `{"id":"msg_probe","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
	}))
	defer server.Close()
	channel := &model.Channel{Type: constant.ChannelTypeClaudeSDK, Name: "sdk", Key: "sdk-fixture", Models: "claude-sonnet-4-6", Group: "default", Status: common.ChannelStatusEnabled}
	require.ErrorContains(t, validateChannel(channel, true), "base URL")
	channel.BaseURL = &server.URL
	require.NoError(t, validateChannel(channel, true))
	require.NoError(t, db.Create(channel).Error)
	models, err := fetchChannelUpstreamModelIDs(channel)
	require.NoError(t, err)
	assert.Equal(t, []string{channel.Models}, models)
	result := testChannel(t.Context(), channel, user.Id, "", "", false)
	require.NoError(t, result.localErr)
	require.Nil(t, result.newAPIError)
}
