package service

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

const claudeConversationSubjectHeader = "X-Sudorouter-Conversation-Subject"
const claudeConversationParentHeader = "X-Sudorouter-Conversation-Parent"
const claudeSessionAffinityHeader = "X-Sudorouter-Session-Affinity"
const claudeConversationAccountingHeader = "X-Sudoapi-Accounting-Source"
const claudeConversationAccountingModeHeader = "X-Sudoapi-Accounting-Mode"
const claudeConversationAccountingMode = "sse-v1"
const ClaudeCommittedReplyEvent = "sudoapi_committed_reply"
const claudeSessionIDHeader = "X-Session-ID"
const claudeHeaderSessionContext = "claude_header_session"

type claudeConversationFederation struct {
	key                   []byte
	channels              map[int]bool
	headerSessionChannels map[int]bool
	delegatedChannels     map[int]bool
	proofKey              ed25519.PrivateKey
}

var claudeConversationSubjects *claudeConversationFederation

// InitClaudeConversationFederation is called once during startup. Only the
// router has the delegated signing key.
func InitClaudeConversationFederation() error {
	file := os.Getenv("SUDOAPI_CONVERSATION_ROUTER_KEY_FILE")
	selected := os.Getenv("SUDOAPI_CONVERSATION_ROUTER_CHANNELS")
	headerSessions := os.Getenv("SUDOAPI_CONVERSATION_ROUTER_HEADER_CHANNELS")
	delegated := os.Getenv("SUDOAPI_CONVERSATION_ROUTER_DELEGATED_CHANNELS")
	proofFile := os.Getenv("SUDOAPI_CONVERSATION_ROUTER_PROOF_KEY_FILE")
	if file == "" && selected == "" && headerSessions == "" && delegated == "" && proofFile == "" {
		return nil
	}
	if !filepath.IsAbs(file) || selected == "" && headerSessions == "" && delegated == "" {
		return errors.New("conversation federation requires an absolute key file and a channel allowlist")
	}
	key, err := readClaudeConversationFederationKey(file)
	if err != nil {
		return err
	}
	channels, err := parseClaudeConversationChannels(selected)
	if err != nil {
		return err
	}
	headerChannels, err := parseClaudeConversationChannels(headerSessions)
	if err != nil {
		return err
	}
	delegatedChannels, err := parseClaudeConversationChannels(delegated)
	if err != nil {
		return err
	}
	federation := &claudeConversationFederation{key: key, channels: channels, headerSessionChannels: headerChannels, delegatedChannels: delegatedChannels}
	if len(delegatedChannels) != 0 || proofFile != "" {
		if !filepath.IsAbs(proofFile) || len(delegatedChannels) == 0 {
			return errors.New("delegated conversation federation requires its own absolute key file and a channel allowlist")
		}
		seed, err := readClaudeConversationFederationKey(proofFile)
		if err != nil {
			return err
		}
		if hmac.Equal(key, seed) {
			return errors.New("delegated conversation federation requires a separate signing key")
		}
		federation.proofKey = ed25519.NewKeyFromSeed(seed)
	}
	claudeConversationSubjects = federation
	return nil
}

func readClaudeConversationFederationKey(file string) ([]byte, error) {
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("conversation federation key must be an owner-private regular file")
	}
	open, err := os.Open(file)
	if err != nil {
		return nil, errors.New("conversation federation key is unavailable")
	}
	defer open.Close()
	opened, err := open.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("conversation federation key changed during startup")
	}
	raw, err := io.ReadAll(io.LimitReader(open, 67))
	if err != nil || len(raw) > 66 {
		return nil, errors.New("conversation federation key is unavailable")
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != sha256.Size {
		return nil, errors.New("conversation federation key must contain 32 hex-encoded bytes")
	}
	return key, nil
}

func parseClaudeConversationChannels(raw string) (map[int]bool, error) {
	if raw == "" {
		return nil, nil
	}
	channels := make(map[int]bool)
	for _, entry := range strings.Split(raw, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(entry))
		if err != nil || id <= 0 {
			return nil, errors.New("conversation federation requires positive channel IDs")
		}
		channels[id] = true
	}
	return channels, nil
}

func (s *claudeConversationFederation) signature(value string) string {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func StampClaudeConversationSubject(c *gin.Context, req *http.Request, channelID, userID int, claude *dto.ClaudeRequest) error {
	caller := c.Request.Header
	var metadata claudeConversationMetadata
	if claude != nil {
		metadata = parseClaudeConversationMetadata(claude.Metadata)
	}
	headerOnly := claude != nil && len(claudeCallerSessionIDs(caller)) != 0 && metadata.id == ""
	c.Set(claudeHeaderSessionContext, headerOnly)
	signed := claudeConversationSubjects.applies(req.Method, req.URL.Path, channelID, headerOnly)
	if scope := claudeOpenCodeTitleScope(c, claude); scope != "" &&
		(c.GetInt("channel_type") == constant.ChannelTypeClaudeSDK || signed) {
		if err := scopeOpenCodeMetadata(req, metadata, scope); err != nil {
			return err
		}
		caller = caller.Clone()
		for _, header := range []string{"X-OpenCode-Session", "X-OpenCode-Session-ID", "X-OpenCode-Parent-Session-ID", claudeSessionAffinityHeader, "X-Parent-Session-ID"} {
			caller.Del(header)
			req.Header.Del(header)
		}
		caller.Set(claudeSessionIDHeader, scope)
		req.Header.Set(claudeSessionIDHeader, scope)
		metadata = claudeConversationMetadata{id: scope, explicit: true}
		return claudeConversationSubjects.stamp(req, caller, channelID, userID, headerOnly, time.Now(), metadata)
	}
	// Routing always uses the original caller. Carry the SDK checkpoint ID only to
	// compatible signed retries, signing each attempt with its own credential.
	session := currentClaudeSDKSession(c)
	affinity := caller.Values("X-OpenCode-Session")
	if session == "" && signed && len(affinity) != 0 && metadata.id != "" {
		root, err := resolveClaudeConversationID(claudeCallerSessionIDs(caller), metadata)
		if err != nil {
			return err
		}
		checkpoint, err := openCodeCheckpointID(caller, root)
		if err != nil {
			return err
		}
		if checkpoint != root {
			session = checkpoint
		}
	}
	kind := c.GetInt("channel_type")
	if session != "" && (kind == constant.ChannelTypeClaudeSDK || kind == constant.ChannelTypeAnthropic && signed) {
		if len(affinity) == 1 && canonicalClaudeConversationID(affinity[0], true) == canonicalClaudeConversationID(metadata.id, metadata.explicit) {
			if err := scopeOpenCodeMetadata(req, metadata, session); err != nil {
				return err
			}
		}
		caller = caller.Clone()
		caller.Set(claudeSessionIDHeader, session)
		req.Header.Set(claudeSessionIDHeader, session)
		metadata = claudeConversationMetadata{id: session, explicit: true}
	}
	return claudeConversationSubjects.stamp(req, caller, channelID, userID, headerOnly, time.Now(), metadata)
}

func (s *claudeConversationFederation) signsAllSessions(channelID int) bool {
	return s.channels[channelID] || s.delegatedChannels[channelID]
}

func (s *claudeConversationFederation) applies(method, path string, channelID int, headerOnly bool) bool {
	return s != nil && (s.signsAllSessions(channelID) || headerOnly && s.headerSessionChannels[channelID]) &&
		method == http.MethodPost && strings.HasSuffix(path, "/v1/messages")
}

func (s *claudeConversationFederation) stamp(req *http.Request, caller http.Header, channelID, userID int, headerOnly bool, now time.Time, metadata claudeConversationMetadata) error {
	// Request passthrough and overrides cannot supply the router's reserved assertion.
	req.Header.Del(claudeConversationSubjectHeader)
	req.Header.Del(claudeConversationParentHeader)
	req.Header.Del(claudeSessionAffinityHeader)
	req.Header.Del(claudeConversationAccountingModeHeader)
	ids := claudeCallerSessionIDs(caller)
	if !s.applies(req.Method, req.URL.Path, channelID, headerOnly && len(ids) != 0) {
		return nil
	}
	if req.URL.Scheme != "https" || userID <= 0 {
		return errors.New("conversation federation requires HTTPS and an authenticated caller")
	}
	credential := ""
	if scheme, value, ok := strings.Cut(req.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		credential = strings.TrimSpace(value)
	}
	if credential == "" {
		credential = req.Header.Get("X-Api-Key")
	}
	if credential == "" {
		return errors.New("conversation federation requires an upstream API key")
	}
	// A different account or upstream key can serve the next turn. The scoped
	// subject is independent of channel; each signed assertion binds its hop.
	subject := s.signature("owner\x00" + strconv.Itoa(userID))
	hop := sha256.Sum256([]byte(credential))
	if headerOnly && len(ids) == 1 && metadata.id == "" && !metadata.explicit {
		root := canonicalClaudeConversationID(ids[0], true)
		branch, err := openCodeCheckpointID(caller, root)
		if err != nil {
			return err
		}
		if branch != root {
			ids = []string{branch}
		}
	}
	// Keep an explicit caller ID across enrolled channel retries. sudoapi
	// validates its cardinality and checks it against body metadata.
	if len(ids) != 0 {
		req.Header[http.CanonicalHeaderKey(claudeSessionIDHeader)] = slices.Clone(ids)
	} else if s.delegatedChannels[channelID] {
		req.Header.Del(claudeSessionIDHeader)
	}
	// Claude Code uses the parent session for routing and identifies each
	// subagent separately. Replace any channel-provided values on enrolled hops.
	for _, name := range []string{"X-Claude-Code-Agent-Id", "X-Claude-Code-Parent-Agent-Id"} {
		if values := caller.Values(name); len(values) != 0 {
			req.Header[name] = slices.Clone(values)
		} else {
			req.Header.Del(name)
		}
	}
	// An affinity hint already identifies the calling session's parent. Pass
	// only its session ID to the enrolled gateway; the hint grants no access.
	if parent := claudeParentSession(caller); parent != "" {
		req.Header.Set(claudeConversationParentHeader, parent)
	}
	hopHash := hex.EncodeToString(hop[:])
	var assertion string
	if s.delegatedChannels[channelID] {
		session, parent, err := delegatedClaudeConversation(req.Header, metadata)
		if err != nil {
			return err
		}
		if session == "" {
			return nil
		}
		assertion, err = signDelegatedClaudeConversation(s.proofKey, subject, hopHash,
			now.Add(claudeRouterProofLifetime).Unix(), session, parent)
		if err != nil {
			return err
		}
	} else {
		unsigned := "v1." + subject + "." + strconv.FormatInt(now.Add(time.Minute).Unix(), 10)
		assertion = unsigned + "." + s.signature(unsigned+"."+hopHash)
	}
	req.Header.Set(claudeConversationSubjectHeader, assertion)
	req.Header.Set(claudeConversationAccountingModeHeader, claudeConversationAccountingMode)
	return nil
}

func claudeParentSession(caller http.Header) string {
	values := caller.Values(claudeSessionAffinityHeader)
	if len(values) != 1 || len(values[0]) > 1024 {
		return ""
	}
	var metadata struct {
		Session string `json:"session_id"`
	}
	if json.Unmarshal([]byte(values[0]), &metadata) != nil || len(metadata.Session) > 256 ||
		strings.IndexFunc(metadata.Session, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		return ""
	}
	return metadata.Session
}

// TakeClaudeCommittedReply consumes a private disposition on an authenticated
// outgoing conversation hop, before the relay forwards any response headers.
func TakeClaudeCommittedReply(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	values := resp.Header.Values(claudeConversationAccountingHeader)
	resp.Header.Del(claudeConversationAccountingHeader)
	return len(values) == 1 && values[0] == "committed_reply" && isAuthenticatedClaudeReply(resp)
}

func AcceptsClaudeAccountingEvents(resp *http.Response) bool {
	return isAuthenticatedClaudeReply(resp) && resp.Request.Header.Get(claudeConversationAccountingModeHeader) == claudeConversationAccountingMode
}

func isAuthenticatedClaudeReply(resp *http.Response) bool {
	return isAuthenticatedClaudeHop(resp) && resp.StatusCode == http.StatusOK
}

func isAuthenticatedClaudeHop(resp *http.Response) bool {
	return resp != nil && resp.Request != nil && resp.Request.URL != nil &&
		resp.Request.URL.Scheme == "https" && resp.Request.Header.Get(claudeConversationSubjectHeader) != ""
}
