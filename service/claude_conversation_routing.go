package service

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

const claudeConversationRoutingContext = "claude_conversation_routing"

// A routing decision belongs to this request and follows it from initial
// selection through affinity, cooldown and relay retries.
type claudeConversationRouting struct {
	channels []int
	required bool
}

func (s *claudeConversationFederation) signingChannels(headerOnly bool) []int {
	if s == nil {
		return nil
	}
	channels := slices.Collect(maps.Keys(s.channels))
	for id := range s.delegatedChannels {
		if !s.channels[id] {
			channels = append(channels, id)
		}
	}
	if headerOnly {
		for id := range s.headerSessionChannels {
			if !s.signsAllSessions(id) {
				channels = append(channels, id)
			}
		}
	}
	return channels
}

// Prefer the shared checkpoint domain for stateful Messages requests when
// their group and model offer it. The ordinary pool serves requests with no
// explicit session and groups with no compatible signed channel.
func PrepareClaudeConversationRouting(c *gin.Context, metadata []byte) {
	if claudeConversationSubjects == nil || c.Request.Method != http.MethodPost ||
		c.Request.URL.Path != "/v1/messages" {
		return
	}
	hasMetadata := hasClaudeConversationMetadata(metadata)
	ids := claudeCallerSessionIDs(c.Request.Header)
	hasHeader := len(ids) == 1 && strings.TrimSpace(ids[0]) != ""
	if !hasMetadata && !hasHeader {
		return
	}
	if channels := claudeConversationSubjects.signingChannels(hasHeader && !hasMetadata); len(channels) != 0 {
		c.Set(claudeConversationRoutingContext, &claudeConversationRouting{channels: channels})
	}
}

func conversationRouting(c *gin.Context) *claudeConversationRouting {
	if c == nil {
		return nil
	}
	value, _ := c.Get(claudeConversationRoutingContext)
	routing, _ := value.(*claudeConversationRouting)
	return routing
}

func requiresSignedClaudeChannel(c *gin.Context) bool {
	routing := conversationRouting(c)
	return routing != nil && routing.required
}

func requireSignedClaudeChannel(c *gin.Context, headerOnly bool) {
	if routing := conversationRouting(c); routing != nil {
		routing.required = true
		return
	}
	if channels := claudeConversationSubjects.signingChannels(headerOnly); len(channels) != 0 {
		c.Set(claudeConversationRoutingContext, &claudeConversationRouting{channels: channels, required: true})
	}
}

// The distributor calls this after validating the affinity hit's normal group,
// model and path constraints. A legacy unsigned hit cannot bypass a signed pool.
func AllowsClaudeConversationAffinity(c *gin.Context, group, modelName string, preferredID int) bool {
	routing := conversationRouting(c)
	if routing == nil {
		return true
	}
	if slices.Contains(routing.channels, preferredID) {
		routing.required = true
		return true
	}
	if routing.required {
		return false
	}
	signed, err := model.GetRandomSatisfiedChannelWithin(group, modelName, 0, c.Request.URL.Path,
		model.ChannelCandidates{Only: routing.channels})
	return err == nil && signed == nil
}
