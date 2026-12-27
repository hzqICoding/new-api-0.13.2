package middleware

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

type turnstileCheckResponse struct {
	Success bool `json:"success"`
}

func TurnstileCheck() gin.HandlerFunc {
	return turnstileCheck(&http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
}

func turnstileCheck(client *http.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		enabled, secret := challengeConfig()
		if !enabled || verifiedChallenge(c) {
			c.Next()
			return
		}
		response := challengeValue(c.Request.URL.RawQuery)
		if response == "" {
			rejectMissingChallenge(c)
			return
		}
		// Presence only grants access to the existing verification step; a
		// non-empty token is never itself evidence of a verified client.
		ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
		defer cancel()
		form := url.Values{"secret": {secret}, "response": {response}, "remoteip": {c.ClientIP()}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(form.Encode()))
		if err != nil {
			verificationUnavailable(c, "request")
			return
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rawRes, err := client.Do(req)
		if err != nil {
			verificationUnavailable(c, "transport")
			return
		}
		defer rawRes.Body.Close()
		var res turnstileCheckResponse
		if rawRes.StatusCode != http.StatusOK || common.DecodeJson(rawRes.Body, &res) != nil {
			verificationUnavailable(c, "verification")
			return
		}
		if !res.Success {
			c.AbortWithStatusJSON(http.StatusOK, gin.H{"success": false, "message": "Turnstile 校验失败，请刷新重试！"})
			return
		}
		session := sessions.Default(c)
		session.Set("turnstile", true)
		if err := session.Save(); err != nil {
			c.AbortWithStatusJSON(http.StatusOK, gin.H{"message": "无法保存会话信息，请重试", "success": false})
			return
		}
		c.Next()
	}
}

func verificationUnavailable(c *gin.Context, reason string) {
	logger.LogWarn(c, authGateTag+" event=verification_unavailable reason="+reason)
	c.AbortWithStatusJSON(http.StatusOK, gin.H{"success": false, "message": "Turnstile 校验暂不可用，请稍后重试。"})
}
