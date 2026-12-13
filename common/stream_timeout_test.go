// sudoapi: Validate the streaming timeout at startup.

package common

import (
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/require"
)

func TestConfiguredStreamingTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        int
	}{
		{"default", "", constant.DefaultStreamingTimeoutSeconds},
		{"configured", "45", 45},
		{"zero", "0", constant.DefaultStreamingTimeoutSeconds},
		{"negative", "-1", constant.DefaultStreamingTimeoutSeconds},
		{"duration overflow", "9223372037", constant.DefaultStreamingTimeoutSeconds},
		{"invalid", "invalid", constant.DefaultStreamingTimeoutSeconds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STREAMING_TIMEOUT", tc.value)
			require.Equal(t, tc.want, configuredStreamingTimeout())
		})
	}
}
