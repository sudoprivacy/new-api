// sudoapi: Validate the streaming timeout at startup.

package common

import (
	"fmt"
	"math"
	"time"

	"github.com/QuantumNous/new-api/constant"
)

func configuredStreamingTimeout() int {
	const name = "STREAMING_TIMEOUT"
	seconds := GetEnvOrDefault(name, constant.DefaultStreamingTimeoutSeconds)
	if seconds <= 0 || int64(seconds) > math.MaxInt64/int64(time.Second) {
		SysError(fmt.Sprintf("%s must be positive and fit in a duration, using default value: %d", name, constant.DefaultStreamingTimeoutSeconds))
		return constant.DefaultStreamingTimeoutSeconds
	}
	return seconds
}
