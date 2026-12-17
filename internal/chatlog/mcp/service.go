package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/sjzar/chatlog/internal/chatlog/ctx"
	"github.com/sjzar/chatlog/internal/chatlog/database"
	"github.com/sjzar/chatlog/internal/chatlog/media"
	"github.com/sjzar/chatlog/internal/mcp"
	"github.com/sjzar/chatlog/pkg/util"
	"github.com/sjzar/chatlog/pkg/util/dat2img"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

const (
	defaultMCPQueryLimit   = 100
	maxMCPQueryLimit       = 1000
	maxInlineImageBytes    = 1_200_000
	maxAutoResolvePerQuery = 40
)

var mdImageLinkRe = regexp.MustCompile(`!\[图片\]\((https?://[^/\s)]*/image/([A-Za-z0-9_.-]+))\)`)

type Service struct {
	ctx *ctx.Context
	db  *database.Service

	mcp *mcp.MCP
}

func NewService(ctx *ctx.Context, db *database.Service) *Service {
	return &Service{
		ctx: ctx,
		db:  db,
	}
}

// GetMCP 获取底层MCP实例
func (s *Service) GetMCP() *mcp.MCP {
	return s.mcp
}

// Start 启动MCP服务
func (s *Service) Start() error {
	s.mcp = mcp.NewMCP()
	go s.worker()
	return nil
}

// Stop 停止MCP服务
func (s *Service) Stop() error {
	if s.mcp != nil {
		s.mcp.Close()
	}
	return nil
}

// worker 处理MCP请求
func (s *Service) worker() {
	for {
		select {
		case p, ok := <-s.mcp.ProcessChan:
			if !ok {
				return
			}
			s.safeProcessMCP(p.Session, p.Request)
		}
	}
}

func (s *Service) safeProcessMCP(session *mcp.Session, req *mcp.Request) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Interface("panic", r).Msg("MCP worker panic recovered")
			if session != nil {
				session.WriteError(req, mcp.ErrInternalError)
			}
		}
	}()
	if session == nil || req == nil {
		return
	}
	s.processMCP(session, req)
}

func (s *Service) HandleSSE(c *gin.Context) {
	s.mcp.HandleSSE(c)
}

func (s *Service) HandleMessages(c *gin.Context) {
	s.mcp.HandleMessages(c)
}

// processMCP 处理MCP请求
func (s *Service) processMCP(session *mcp.Session, req *mcp.Request) {
	var err error
	switch req.Method {
	case mcp.MethodInitialize:
		err = s.initialize(session, req)
	case mcp.MethodToolsList:
		err = s.sendCustomParams(session, req, mcp.M{"tools": []mcp.Tool{
			ToolContact,
			ToolChatRoom,
			ToolRecentChat,
			ToolChatLog,
			ToolGetImage,
			ToolRefreshImageKey,
		}})
	case mcp.MethodToolsCall:
		err = s.toolsCall(session, req)
	case mcp.MethodPromptsList:
		err = s.sendCustomParams(session, req, mcp.M{"prompts": []mcp.Prompt{}})
	case mcp.MethodResourcesList:
		err = s.sendCustomParams(session, req, mcp.M{"resources": []mcp.Resource{
			ResourceRecentChat,
		}})
	case mcp.MethodResourcesTemplateList:
		err = s.sendCustomParams(session, req, mcp.M{"resourceTemplates": []mcp.ResourceTemplate{
			ResourceTemplateContact,
			ResourceTemplateChatRoom,
			ResourceTemplateChatlog,
		}})
	case mcp.MethodResourcesRead:
		err = s.resourcesRead(session, req)
	case mcp.MethodPing:
		err = s.sendCustomParams(session, req, struct{}{})
	default:
		err = mcp.ErrMethodNotFound
	}

	if err != nil {
		session.WriteError(req, err)
	}
}

// initialize 处理初始化请求
func (s *Service) initialize(session *mcp.Session, req *mcp.Request) error {
	initReq, err := parseParams[mcp.InitializeRequest](req.Params)
	if err != nil {
		return fmt.Errorf("解析初始化参数失败: %v", err)
	}
	session.SaveClientInfo(initReq.ClientInfo)

	return session.WriteResponse(req, InitializeResponse)
}

// toolsCall 处理工具调用
func (s *Service) toolsCall(session *mcp.Session, req *mcp.Request) error {
	callReq, err := parseParams[mcp.ToolsCallRequest](req.Params)
	if err != nil {
		return fmt.Errorf("解析工具调用参数失败: %v", err)
	}

	buf := &bytes.Buffer{}
	args := callReq.Arguments
	if args == nil {
		args = mcp.M{}
	}

	switch callReq.Name {
	case "query_contact":
		query, _, err := getOptionalStringArg(args, "query")
		if err != nil {
			return mcp.ErrInvalidParams
		}
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(args["limit"]),
			util.MustAnyToInt(args["offset"]),
		)
		list, err := s.db.GetContacts(query, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取联系人列表: %v", err)
		}
		buf.WriteString("UserName,Alias,Remark,NickName\n")
		for _, contact := range list.Items {
			buf.WriteString(fmt.Sprintf("%s,%s,%s,%s\n", contact.UserName, contact.Alias, contact.Remark, contact.NickName))
		}
	case "query_chat_room":
		query, _, err := getOptionalStringArg(args, "query")
		if err != nil {
			return mcp.ErrInvalidParams
		}
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(args["limit"]),
			util.MustAnyToInt(args["offset"]),
		)
		list, err := s.db.GetChatRooms(query, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取群聊列表: %v", err)
		}
		buf.WriteString("Name,Remark,NickName,Owner,UserCount\n")
		for _, chatRoom := range list.Items {
			buf.WriteString(fmt.Sprintf("%s,%s,%s,%s,%d\n", chatRoom.Name, chatRoom.Remark, chatRoom.NickName, chatRoom.Owner, len(chatRoom.Users)))
		}
	case "query_recent_chat":
		query, _, err := getOptionalStringArg(args, "query")
		if err != nil {
			return mcp.ErrInvalidParams
		}
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(args["limit"]),
			util.MustAnyToInt(args["offset"]),
		)
		data, err := s.db.GetSessions(query, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取会话列表: %v", err)
		}
		for _, session := range data.Items {
			buf.WriteString(session.PlainText(120))
			buf.WriteString("\n")
		}
	case "chatlog":
		_time, exists, err := getOptionalStringArg(args, "time")
		if err != nil || !exists {
			return mcp.ErrInvalidParams
		}
		start, end, ok := util.TimeRangeOf(_time)
		if !ok {
			return mcp.ErrInvalidParams
		}
		talker, _, err := getOptionalStringArg(args, "talker")
		if err != nil {
			return mcp.ErrInvalidParams
		}
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(args["limit"]),
			util.MustAnyToInt(args["offset"]),
		)
		messages, err := s.db.GetMessages(start, end, talker, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取聊天记录: %v", err)
		}
		host := s.httpHost()
		for _, m := range messages {
			buf.WriteString(m.PlainText(len(talker) == 0, host))
			buf.WriteString("\n")
		}
		enriched := s.enrichChatlogImages(buf.String())
		buf.Reset()
		buf.WriteString(enriched)
	case "get_image":
		key, exists, err := getOptionalStringArg(args, "key")
		if err != nil || !exists || key == "" {
			return mcp.ErrInvalidParams
		}
		preferThumb := getOptionalBoolArg(args, "thumbnail", false)
		includeImage := getOptionalBoolArg(args, "include_image", true)
		resolved, err := media.ResolveImage(s.ctx, s.db, key, preferThumb)
		if err != nil {
			return fmt.Errorf("无法解密图片 %s: %v", key, err)
		}
		metaJSON, _ := json.MarshalIndent(resolved, "", "  ")
		contents := []mcp.Content{
			{Type: "text", Text: string(metaJSON)},
		}
		if includeImage {
			raw, rerr := os.ReadFile(resolved.Path)
			if rerr != nil {
				return fmt.Errorf("无法读取解密后的图片文件: %v", rerr)
			}
			inlineBytes, inlineMime := dat2img.CompressForInline(resolved.Path, raw, resolved.MimeType, maxInlineImageBytes)
			contents = append(contents, mcp.Content{
				Type:     "image",
				Data:     base64.StdEncoding.EncodeToString(inlineBytes),
				MimeType: inlineMime,
			})
		}
		return session.WriteResponse(req, mcp.ToolsCallResponse{
			Content: contents,
			IsError: false,
		})
	case "refresh_image_key":
		pid := util.MustAnyToInt(args["pid"])
		aesFull, xorKey, err := media.RefreshV2ImageKeys(s.ctx, pid)
		if err != nil {
			return fmt.Errorf("lldb 提取图片密钥失败: %v", err)
		}
		out, _ := json.MarshalIndent(mcp.M{
			"img_aes_key":      aesFull[:16],
			"img_aes_key_full": aesFull,
			"img_xor_key":      fmt.Sprintf("0x%02x", xorKey),
			"verified":         true,
		}, "", "  ")
		buf.Write(out)
	default:
		return fmt.Errorf("未支持的工具: %s", callReq.Name)
	}

	resp := mcp.ToolsCallResponse{
		Content: []mcp.Content{
			{Type: "text", Text: buf.String()},
		},
		IsError: false,
	}
	return session.WriteResponse(req, resp)
}

// resourcesRead 处理资源读取
func (s *Service) resourcesRead(session *mcp.Session, req *mcp.Request) error {
	readReq, err := parseParams[mcp.ResourcesReadRequest](req.Params)
	if err != nil {
		return fmt.Errorf("解析资源读取参数失败: %v", err)
	}

	u, err := url.Parse(readReq.URI)
	if err != nil {
		return fmt.Errorf("无法解析URI: %v", err)
	}

	buf := &bytes.Buffer{}
	switch u.Scheme {
	case "contact":
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(u.Query().Get("limit")),
			util.MustAnyToInt(u.Query().Get("offset")),
		)

		list, err := s.db.GetContacts(u.Host, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取联系人列表: %v", err)
		}
		buf.WriteString("UserName,Alias,Remark,NickName\n")
		for _, contact := range list.Items {
			buf.WriteString(fmt.Sprintf("%s,%s,%s,%s\n", contact.UserName, contact.Alias, contact.Remark, contact.NickName))
		}
	case "chatroom":
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(u.Query().Get("limit")),
			util.MustAnyToInt(u.Query().Get("offset")),
		)
		list, err := s.db.GetChatRooms(u.Host, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取群聊列表: %v", err)
		}
		buf.WriteString("Name,Remark,NickName,Owner,UserCount\n")
		for _, chatRoom := range list.Items {
			buf.WriteString(fmt.Sprintf("%s,%s,%s,%s,%d\n", chatRoom.Name, chatRoom.Remark, chatRoom.NickName, chatRoom.Owner, len(chatRoom.Users)))
		}
	case "session":
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(u.Query().Get("limit")),
			util.MustAnyToInt(u.Query().Get("offset")),
		)
		data, err := s.db.GetSessions("", limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取会话列表: %v", err)
		}
		for _, session := range data.Items {
			buf.WriteString(session.PlainText(120))
			buf.WriteString("\n")
		}
	case "chatlog":
		start, end, ok := util.TimeRangeOf(strings.TrimPrefix(u.Path, "/"))
		if !ok {
			return mcp.ErrInvalidParams
		}
		limit, offset := sanitizeLimitOffset(
			util.MustAnyToInt(u.Query().Get("limit")),
			util.MustAnyToInt(u.Query().Get("offset")),
		)
		messages, err := s.db.GetMessages(start, end, u.Host, limit, offset)
		if err != nil {
			return fmt.Errorf("无法获取聊天记录: %v", err)
		}
		host := s.httpHost()
		for _, m := range messages {
			buf.WriteString(m.PlainText(len(u.Host) == 0, host))
			buf.WriteString("\n")
		}
	default:
		return fmt.Errorf("不支持的URI: %s", readReq.URI)
	}

	resp := mcp.ReadingResource{
		Contents: []mcp.ReadingResourceContent{
			{URI: readReq.URI, Text: buf.String()},
		},
	}
	return session.WriteResponse(req, resp)
}

// sendCustomParams 发送自定义参数
func (s *Service) sendCustomParams(session *mcp.Session, req *mcp.Request, params interface{}) error {
	b, err := json.Marshal(mcp.NewResponse(req.ID, params))
	if err != nil {
		return fmt.Errorf("无法序列化响应: %v", err)
	}
	session.Write(b)
	return nil
}

// parseParams 解析参数
func parseParams[T any](params interface{}) (*T, error) {
	if params == nil {
		return nil, errors.New("params is nil")
	}

	// 将 params 重新编码为 JSON
	jsonData, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("无法编码 params: %v", err)
	}

	// 解码到目标结构体
	var result T
	if err := json.Unmarshal(jsonData, &result); err != nil {
		return nil, fmt.Errorf("无法解码为目标结构体: %v", err)
	}

	return &result, nil
}

func (s *Service) httpHost() string {
	if s.ctx != nil && strings.TrimSpace(s.ctx.HTTPAddr) != "" {
		return strings.TrimSpace(s.ctx.HTTPAddr)
	}
	return "127.0.0.1:5030"
}

func (s *Service) enrichChatlogImages(text string) string {
	if !strings.Contains(text, "/image/") {
		return text
	}
	cache := make(map[string]string)
	resolvedCount := 0
	return mdImageLinkRe.ReplaceAllStringFunc(text, func(match string) string {
		sub := mdImageLinkRe.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		imgURL, key := sub[1], sub[2]
		if note, ok := cache[key]; ok {
			return fmt.Sprintf("![图片](%s) %s", imgURL, note)
		}
		if resolvedCount >= maxAutoResolvePerQuery {
			return fmt.Sprintf("![图片](%s) [image_key=%s | 可调用 get_image 查看]", imgURL, key)
		}
		resolvedCount++
		res, err := media.ResolveImage(s.ctx, s.db, key, false)
		if err != nil {
			note := fmt.Sprintf("[image_key=%s | 未解密: %v]", key, err)
			cache[key] = note
			return fmt.Sprintf("![图片](%s) %s", imgURL, note)
		}
		kind := "原图"
		if res.IsThumbnail {
			kind = "缩略图"
		}
		dim := ""
		if res.Width > 0 && res.Height > 0 {
			dim = fmt.Sprintf(" %dx%d", res.Width, res.Height)
		}
		note := fmt.Sprintf("[%s%s | local_path=%s | image_key=%s]", kind, dim, res.Path, res.Key)
		cache[key] = note
		return fmt.Sprintf("![图片](%s) %s", imgURL, note)
	})
}

func getOptionalBoolArg(args mcp.M, key string, defaultVal bool) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return defaultVal
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return defaultVal
}

func getOptionalStringArg(args mcp.M, key string) (string, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return "", false, nil
	}
	str, ok := v.(string)
	if !ok {
		return "", false, fmt.Errorf("argument %q must be string", key)
	}
	return strings.TrimSpace(str), true, nil
}

func sanitizeLimitOffset(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = defaultMCPQueryLimit
	}
	if limit > maxMCPQueryLimit {
		limit = maxMCPQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}
