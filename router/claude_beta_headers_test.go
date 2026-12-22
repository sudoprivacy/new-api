// sudoapi: Preserve all Claude capability header values.

package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeMessagesPreserveAutoModeBeta(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.UserSubscription{}, &model.SubscriptionPlan{}))
	service.InitHttpClient()

	const baseBeta = "claude-code-20250219"
	const safeguardBeta = "dangerous-tool-use-2026-09-03"
	const modelName = "claude-sonnet-4-6"
	previousRatios := ratio_setting.ModelRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-sonnet-4-6":1.5}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios)) })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		hasSafeguards := gjson.GetBytes(body, "safeguards.0.type").String() == "dangerous_tool_use"
		betas := strings.Join(r.Header.Values("Anthropic-Beta"), ",")
		w.Header().Set("Content-Type", "application/json")
		if !hasSafeguards || betas != baseBeta+","+safeguardBeta {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"backend_unsupported_request","message":"The Auto Mode request did not carry the full safeguard capability"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"REVIEWED"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	// A stock Claude CLI affinity rule passes the caller's header through again
	// after the adaptor builds the outgoing request.
	affinity := operation_setting.GetChannelAffinitySetting()
	previous := *affinity
	*affinity = operation_setting.ChannelAffinitySetting{
		Enabled: true, MaxEntries: 100, DefaultTTLSeconds: 60,
		Rules: []operation_setting.ChannelAffinityRule{{
			Name: "safeguard-fixture", ModelRegex: []string{"^claude-"}, PathRegex: []string{"/v1/messages"},
			KeySources: []operation_setting.ChannelAffinityKeySource{{Type: "gjson", Path: "metadata.user_id"}},
			ParamOverrideTemplate: map[string]interface{}{"operations": []map[string]interface{}{{
				"mode": "pass_headers", "value": []string{"Anthropic-Beta"}, "keep_origin": true,
			}}},
		}},
	}
	t.Cleanup(func() {
		service.ClearChannelAffinityCacheAll()
		*affinity = previous
	})
	require.NoError(t, model.BatchInsertChannels([]model.Channel{{
		Id: 42, Name: "safeguard-fixture", Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled,
		Key: "upstream-fixture", BaseURL: &upstream.URL, Models: modelName, Group: "default",
	}}))
	model.InitChannelCache()
	user := model.User{Username: "safeguard-fixture", Status: common.UserStatusEnabled, Group: "default", Quota: 10000000}
	require.NoError(t, model.DB.Create(&user).Error)
	const key = "safeguardfixturekey"
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: key, Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	gateway := httptest.NewServer(engine)
	defer gateway.Close()
	const body = `{"model":"claude-sonnet-4-6","max_tokens":8,"metadata":{"user_id":"safeguard-session"},"messages":[{"role":"user","content":"Fixture task"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{}}]}`
	for _, test := range []struct {
		name     string
		betas    []string
		code     int
		response string
	}{
		{"separate_field_lines", []string{baseBeta, safeguardBeta}, http.StatusOK, "REVIEWED"},
		{"combined_field_line", []string{baseBeta + "," + safeguardBeta}, http.StatusOK, "REVIEWED"},
		{"missing_safeguard_beta", []string{baseBeta}, http.StatusBadRequest, "did not carry the full safeguard capability"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodPost, gateway.URL+"/v1/messages", strings.NewReader(body))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("x-api-key", key)
			for _, beta := range test.betas {
				request.Header.Add("Anthropic-Beta", beta)
			}
			response, err := gateway.Client().Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			result, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, test.code, response.StatusCode, "%s", result)
			require.Contains(t, string(result), test.response)
		})
	}
}
