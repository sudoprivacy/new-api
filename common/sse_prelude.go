// sudoapi: Track transport-only writes before a Claude reply.

package common

import (
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const ssePreludeKey = "relay_sse_prelude"

type ssePrelude struct {
	size int
}

func TrackSSEPrelude(c *gin.Context) {
	if !c.Writer.Written() {
		c.Set(ssePreludeKey, &ssePrelude{size: c.Writer.Size()})
	}
}

// WriteSSEPrelude writes only protocol keepalives or progress frames.
// As with other SSE writes, callers serialize writes at the stream level.
func WriteSSEPrelude(c *gin.Context, frame string) error {
	prelude := trackedSSEPrelude(c)
	tracking := prelude != nil && prelude.size == c.Writer.Size()
	n, err := c.Writer.WriteString(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if tracking {
		if err != nil {
			c.Set(ssePreludeKey, nil)
		} else {
			prelude.size = c.Writer.Size()
		}
	}
	return err
}

// HasOnlySSEPrelude requires every byte sent so far to have come from
// WriteSSEPrelude. Ordinary writes commit the response to this attempt.
func HasOnlySSEPrelude(c *gin.Context) bool {
	prelude := trackedSSEPrelude(c)
	if prelude == nil || prelude.size <= 0 || prelude.size != c.Writer.Size() || c.Writer.Status() != http.StatusOK {
		return false
	}
	mediaType, _, _ := strings.Cut(c.Writer.Header().Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

func trackedSSEPrelude(c *gin.Context) *ssePrelude {
	value, _ := c.Get(ssePreludeKey)
	prelude, _ := value.(*ssePrelude)
	return prelude
}
