package mcp

import (
	"encoding/json"
	"io"
	"net"
	"strings"

	"github.com/gin-gonic/gin"
)

type Session struct {
	id string
	w  io.Writer
	c  *ClientInfo

	origin   string
	remoteIP string
}

func NewSession(c *gin.Context, id string) *Session {
	return &Session{
		id:       id,
		w:        NewSSEWriter(c, id),
		origin:   strings.TrimSpace(c.GetHeader("Origin")),
		remoteIP: remoteIP(c.Request.RemoteAddr),
	}
}

func (s *Session) Write(p []byte) (n int, err error) {
	return s.w.Write(p)
}

func (s *Session) WriteError(req *Request, err error) {
	var reqID interface{}
	if req != nil {
		reqID = req.ID
	}

	code := 500
	if mcpErr, ok := err.(*Error); ok {
		code = mcpErr.Code
	}

	resp := NewErrorResponse(reqID, code, err)
	b, err := json.Marshal(resp)
	if err != nil {
		return
	}
	s.Write(b)
}

func (s *Session) WriteResponse(req *Request, data interface{}) error {
	resp := NewResponse(req.ID, data)
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	s.Write(b)
	return nil
}

func (s *Session) SaveClientInfo(c *ClientInfo) {
	s.c = c
}

func (s *Session) MatchRequest(c *gin.Context) bool {
	if s == nil || c == nil || c.Request == nil {
		return false
	}

	reqOrigin := strings.TrimSpace(c.GetHeader("Origin"))
	if (s.origin == "") != (reqOrigin == "") {
		return false
	}
	if s.origin != "" && s.origin != reqOrigin {
		return false
	}

	reqRemoteIP := remoteIP(c.Request.RemoteAddr)
	if s.remoteIP == "" || reqRemoteIP == "" {
		return false
	}
	return s.remoteIP == reqRemoteIP
}

func remoteIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}
