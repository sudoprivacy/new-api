// sudoapi: Isolate stock OpenCode title generation from its conversation.

package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/sjson"
)

const claudeOpenCodeTitleScopeKey = "claude_opencode_title_scope"

// Stock OpenCode uses its conversation's affinity headers on both the main
// transcript and the independent title generation request. Keep the caller's
// affinity for scheduling, and give only the title a request-local hop ID.
func claudeOpenCodeTitleScope(c *gin.Context, request *dto.ClaudeRequest) string {
	if value, ok := c.Get(claudeOpenCodeTitleScopeKey); ok {
		return value.(string)
	}
	var scope string
	if isOpenCodeTitleRequest(c.Request, request) {
		scope = uuid.NewString()
	}
	c.Set(claudeOpenCodeTitleScopeKey, scope)
	return scope
}

func isOpenCodeTitleRequest(in *http.Request, request *dto.ClaudeRequest) bool {
	if request == nil || in.Method != http.MethodPost || !strings.HasSuffix(in.URL.Path, "/v1/messages") ||
		request.ToolChoice != nil || len(request.Messages) != 1 ||
		request.Messages[0].Role != "user" || len(request.McpServers) != 0 || len(request.Container) != 0 ||
		request.HasUnmodeledFields() {
		return false
	}
	if request.Tools != nil {
		if tools, ok := request.Tools.([]any); !ok || len(tools) > 0 {
			return false
		}
	}
	headers := in.Header
	affinity, branch := headers.Values("X-OpenCode-Session"), headers.Values("X-OpenCode-Session-ID")
	if len(affinity) != 1 || len(branch) != 1 || !strings.HasPrefix(headers.Get("User-Agent"), "opencode/") ||
		headers.Get("X-OpenCode-Client") == "" || len(headers.Values("X-Claude-Code-Agent-Id")) != 0 ||
		len(headers.Values("X-Claude-Code-Parent-Agent-Id")) != 0 {
		return false
	}
	if len(request.Metadata) != 0 {
		var fields map[string]string
		if common.Unmarshal(request.Metadata, &fields) != nil {
			return false
		}
		for key := range fields {
			if key != "user_id" {
				return false
			}
		}
	}
	root, err := resolveClaudeConversationID(claudeCallerSessionIDs(headers), parseClaudeConversationMetadata(request.Metadata))
	if err != nil || root == "" || canonicalClaudeConversationID(affinity[0], true) != root {
		return false
	}
	if _, err := openCodeCheckpointID(headers, root); err != nil {
		return false
	}
	system := request.ParseSystem()
	if len(system) != 1 || system[0].Type != "text" ||
		!strings.HasPrefix(system[0].GetText(), "You name conversations so the user can find them later in a list of past sessions.\n\n") {
		return false
	}
	content, err := request.Messages[0].ParseContent()
	if err != nil || len(content) != 1 || content[0].Type != "text" {
		return false
	}
	prompt := content[0].GetText()
	opening := strings.HasPrefix(prompt, "Here is the first message of the conversation:\n\n<message>\n")
	if opening && strings.HasSuffix(prompt, "\n</message>\n\nReply with only the title.") {
		return true
	}
	return (opening || strings.HasPrefix(prompt, "Here is the conversation so far:\n\n<conversation>\n")) &&
		strings.HasSuffix(prompt, "\nReply with only a different title.")
}

// Keep the caller's return path and routing affinity on the root. Only the
// private hop carries the validated branch or request-local title identity.
func scopeOpenCodeMetadata(req *http.Request, original claudeConversationMetadata, session string) error {
	root := canonicalClaudeConversationID(original.id, original.explicit)
	if root == "" || root == session || req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	raw, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return err
	}
	var body struct {
		Metadata json.RawMessage
	}
	if err := common.Unmarshal(raw, &body); err != nil {
		return err
	}
	wire := parseClaudeConversationMetadata(body.Metadata)
	if wire.id != "" {
		if _, err := resolveClaudeConversationID([]string{root}, wire); err != nil {
			return err
		}
		var metadata struct {
			UserID string `json:"user_id"`
		}
		if err := common.Unmarshal(body.Metadata, &metadata); err != nil {
			return err
		}
		userID := session
		if strings.HasPrefix(strings.TrimSpace(metadata.UserID), "{") {
			scoped, err := sjson.Set(strings.TrimSpace(metadata.UserID), "session_id", session)
			if err != nil {
				return err
			}
			userID = scoped
		} else if claudeLegacyConversationMetadata.MatchString(metadata.UserID) &&
			len(session) == 36 && canonicalClaudeConversationID(session, false) != "" {
			userID = metadata.UserID[:len(metadata.UserID)-36] + session
		}
		raw, err = sjson.SetBytes(raw, "metadata.user_id", userID)
		if err != nil {
			return err
		}
	}
	req.ContentLength = int64(len(raw))
	req.Header.Del("Content-Length")
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	req.Body = io.NopCloser(bytes.NewReader(raw))
	return nil
}
