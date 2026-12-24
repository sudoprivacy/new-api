// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
)

type Adaptor struct {
	claude.Adaptor
	// Upstream alias to client tool name, set per attempt by DoRequest.
	toolNames map[string]string
}

func (a *Adaptor) GetChannelName() string {
	return constant.GetChannelTypeName(constant.ChannelTypeClaudeSDK)
}

// SudoAPI negotiates the Messages capabilities with its worker and provider.
// Keep the outbound body and beta values available to that negotiation.
func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (any, error) {
	if err := service.PrepareClaudeSDKConversation(c, info); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	// Bodies that declare no aliased tool are forwarded byte for byte.
	data, a.toolNames, err = aliasToolNames(data)
	if err != nil {
		return nil, err
	}
	outbound, closer, err := relaycommon.NewOutboundJSONBody(data)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	return a.Adaptor.DoRequest(c, info, outbound)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (any, *types.NewAPIError) {
	if len(a.toolNames) > 0 {
		body, err := restoreToolNames(resp.Body, info.IsStream, a.toolNames)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		resp.Body = body
	}
	return a.Adaptor.DoResponse(c, resp, info)
}
