// sudoapi: Reject Claude streams without an upstream message before billing.

package claude

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/relaykit/types"
)

func emptyClaudeStreamError() *types.NewAPIError {
	// The upstream may still be working after the client disconnected. Retrying
	// would start duplicate work; let the existing error path refund any reserve.
	return types.NewErrorWithStatusCode(errors.New("upstream stream ended before a message was received"),
		types.ErrorCodeEmptyResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}
