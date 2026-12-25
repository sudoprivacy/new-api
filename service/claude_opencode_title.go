// sudoapi: Isolate stock OpenCode title generation from its conversation.

package service

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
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
		len(request.Metadata) != 0 || request.ToolChoice != nil || len(request.Messages) != 1 ||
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
	root, err := resolveClaudeConversationID(claudeCallerSessionIDs(headers), claudeConversationMetadata{})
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
