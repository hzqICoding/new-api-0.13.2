package channel

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

const chatScopeHeader = "X-Carpool-Chat-Scope"

// Only the authenticated gateway can choose the managed seat namespace.
// The upstream channel credential and downstream token never leave their
// normal authentication fields. No prompt or request body is read here.
func setCodexChatScope(c *gin.Context, req *http.Request, info *relaycommon.RelayInfo) {
	if req.Method != http.MethodPost || req.URL.Path != "/v1/chat/completions" ||
		req.URL.Scheme != "http" || !strings.EqualFold(req.URL.Host, "codex2api:8080") || req.URL.User != nil {
		return
	}
	for name := range req.Header {
		if strings.EqualFold(name, chatScopeHeader) {
			delete(req.Header, name)
		}
	}
	if info == nil || info.ChannelMeta == nil || info.IsChannelTest || !model.IsCarpoolSeatGroup(info.UsingGroup) ||
		info.UserId <= 0 || info.TokenId <= 0 || info.ChannelId <= 0 || info.TokenKey == "" {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	mac := hmac.New(sha256.New, []byte(info.TokenKey))
	fmt.Fprintf(mac, "carpool-chat-v1:%d:%d:%d", info.UserId, info.TokenId, info.ChannelId)
	req.Header.Set(chatScopeHeader, hex.EncodeToString(mac.Sum(nil)))
	if c == nil || c.Request == nil {
		return
	}
	// Preserve thread semantics without forwarding the client's literal ID.
	for _, name := range []string{"Session-Id", "Session_id", "Conversation-Id", "Conversation_id", "X-Session-Id", "X-Session-Affinity"} {
		if value := strings.TrimSpace(c.Request.Header.Get(name)); value != "" && len(value) <= 512 {
			fmt.Fprintf(mac, ":thread:%s", value)
			req.Header.Set("Session-Id", hex.EncodeToString(mac.Sum(nil)))
			break
		}
	}
}
