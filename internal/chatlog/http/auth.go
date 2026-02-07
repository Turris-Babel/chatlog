package http

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/sjzar/chatlog/internal/errors"

	"github.com/gin-gonic/gin"
)

const (
	AuthHeaderToken = "X-Chatlog-Token"
	AuthBearer      = "Bearer "
)

func (s *Service) AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isValidToken(extractToken(c), s.ctx.APIToken) {
			errors.Err(c, errors.Unauthorized("invalid or missing authentication token"))
			c.Abort()
			return
		}
		c.Next()
	}
}

func extractToken(c *gin.Context) string {
	token := strings.TrimSpace(c.GetHeader(AuthHeaderToken))
	if token != "" {
		return token
	}

	auth := strings.TrimSpace(c.GetHeader("Authorization"))
	if strings.HasPrefix(auth, AuthBearer) {
		return strings.TrimSpace(strings.TrimPrefix(auth, AuthBearer))
	}
	return ""
}

func isValidToken(got string, expect string) bool {
	if got == "" || expect == "" {
		return false
	}
	if len(got) != len(expect) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expect)) == 1
}

func writePlainText(c *gin.Context, contentType string) {
	c.Writer.Header().Set("Content-Type", contentType)
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
}

func writeStatusMessage(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{
		"code":    http.StatusText(status),
		"message": message,
	})
}
