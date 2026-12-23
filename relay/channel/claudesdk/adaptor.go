// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"io"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
)

type Adaptor struct {
	claude.Adaptor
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
	return a.Adaptor.DoRequest(c, info, body)
}
