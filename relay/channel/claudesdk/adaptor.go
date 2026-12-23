// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

type Adaptor struct {
	claude.Adaptor
}

func (a *Adaptor) GetChannelName() string {
	return constant.GetChannelTypeName(constant.ChannelTypeClaudeSDK)
}

// Both native body passthrough and converted requests reach this point after
// parameter overrides. Keep the original body available for other channels.
func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (any, error) {
	data, err := prepareMessages(c, info, body)
	if err != nil {
		var rejection *types.NewAPIError
		if errors.As(err, &rejection) {
			return nil, rejection
		}
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	outbound, closer, err := relaycommon.NewOutboundJSONBody(data)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	return channel.DoApiRequest(a, c, info, outbound)
}

// Affinity rules and wildcard passthrough can restore client betas after
// SetupRequestHeader. Only a literal channel override bypasses filtering.
func (a *Adaptor) FinalizeRequestHeader(header http.Header, info *relaycommon.RelayInfo) {
	for name, value := range info.HeadersOverride {
		if !strings.EqualFold(strings.TrimSpace(name), "Anthropic-Beta") {
			continue
		}
		if beta, ok := value.(string); ok && !strings.HasPrefix(strings.TrimSpace(beta), "{client_header:") {
			header.Set("Anthropic-Beta", beta)
			return
		}
	}
	var allowed []string
	seen := make(map[string]bool)
	for _, line := range header.Values("Anthropic-Beta") {
		for item := range strings.SplitSeq(line, ",") {
			beta := strings.TrimSpace(item)
			switch beta {
			case "claude-code-20250219", "advanced-tool-use-2025-11-20", "dangerous-tool-use-2026-09-03":
				if !seen[beta] {
					allowed = append(allowed, beta)
					seen[beta] = true
				}
			}
		}
	}
	header.Del("Anthropic-Beta")
	if len(allowed) > 0 {
		header.Set("Anthropic-Beta", strings.Join(allowed, ","))
	}
}
