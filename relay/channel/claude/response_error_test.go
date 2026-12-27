// sudoapi: Preserve Claude failure status across HTTP and server-sent events.
package claude

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClaudeStreamSessionErrorWithoutNumericStatus(t *testing.T) {
	cases := []struct {
		kind   string
		status int
	}{
		{"checkpoint_mismatch", http.StatusConflict},
		{"checkpoints_disabled", http.StatusServiceUnavailable},
		{"unknown_session", http.StatusConflict},
		{"conversation_in_progress", http.StatusConflict},
		{"session_backend_conflict", http.StatusConflict},
		{"privacy_rejected", http.StatusUnprocessableEntity},
		{"privacy_unavailable", http.StatusServiceUnavailable},
		{"unexpected_error", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			payload := `{"type":"error","error":{"type":"` + tc.kind + `","message":"test failure"}}`
			err := HandleStreamResponseData(nil, nil, nil, payload)
			require.NotNil(t, err)
			require.Equal(t, tc.status, err.StatusCode)
			require.Equal(t, tc.kind, err.ToClaudeError().Type)
		})
	}
}
