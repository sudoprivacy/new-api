// sudoapi: Claude SDK channel compatibility.

package common

import (
	"net/http"
	"strings"
)

// ForwardedHeaderValue reads a header into a scalar configuration override.
// Anthropic-Beta is a comma-separated list, even across multiple header lines.
func ForwardedHeaderValue(headers http.Header, name string) string {
	if strings.EqualFold(name, "Anthropic-Beta") {
		return strings.Join(headers.Values(name), ",")
	}
	return headers.Get(name)
}
