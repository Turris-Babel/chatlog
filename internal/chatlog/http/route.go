package http

import (
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/sjzar/chatlog/internal/chatlog/media"
	"github.com/sjzar/chatlog/internal/errors"
	"github.com/sjzar/chatlog/pkg/util"
	"github.com/sjzar/chatlog/pkg/util/dat2img"
	"github.com/sjzar/chatlog/pkg/util/silk"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

// EFS holds embedded file system data for static assets.
//
//go:embed static
var EFS embed.FS

const (
	DefaultQueryLimit = 100
	MaxQueryLimit     = 1000
)

var mediaRootWhitelist = map[string]struct{}{
	"msg":         {},
	"FileStorage": {},
	"Message":     {},
	"db_storage":  {},
}

func (s *Service) initRouter() {

	router := s.GetRouter()

	staticDir, _ := fs.Sub(EFS, "static")
	router.StaticFS("/static", http.FS(staticDir))
	router.StaticFileFS("/favicon.ico", "./favicon.ico", http.FS(staticDir))
	router.StaticFileFS("/", "./index.htm", http.FS(staticDir))

	// Media
	router.GET("/image/:key", s.GetImage)
	router.GET("/video/:key", s.GetVideo)
	router.GET("/file/:key", s.GetFile)
	router.GET("/voice/:key", s.GetVoice)
	router.GET("/data/*path", s.GetMediaData)

	protected := router.Group("/")
	protected.Use(s.AuthMiddleware())

	// MCP Server (protected)
	{
		protected.GET("/sse", s.mcp.HandleSSE)
		protected.POST("/messages", s.mcp.HandleMessages)
		// mcp inspector is shit
		// https://github.com/modelcontextprotocol/inspector/blob/aeaf32f/server/src/index.ts#L155
		protected.POST("/message", s.mcp.HandleMessages)
	}

	// API V1 Router (protected)
	api := protected.Group("/api/v1")
	{
		api.GET("/chatlog", s.GetChatlog)
		api.GET("/contact", s.GetContacts)
		api.GET("/chatroom", s.GetChatRooms)
		api.GET("/session", s.GetSessions)
	}

	router.NoRoute(s.NoRoute)
}

// NoRoute handles 404 Not Found errors. If the request URL starts with "/api"
// or "/static", it responds with a JSON error. Otherwise, it redirects to the root path.
func (s *Service) NoRoute(c *gin.Context) {
	path := c.Request.URL.Path
	switch {
	case strings.HasPrefix(path, "/api"), strings.HasPrefix(path, "/static"):
		errors.Err(c, errors.New(nil, http.StatusNotFound, "not found"))
	default:
		c.Header("Cache-Control", "no-cache, no-store, max-age=0, must-revalidate, value")
		c.Redirect(http.StatusFound, "/")
	}
}

func (s *Service) GetChatlog(c *gin.Context) {

	q := struct {
		Time   string `form:"time"`
		Talker string `form:"talker"`
		Limit  int    `form:"limit"`
		Offset int    `form:"offset"`
		Format string `form:"format"`
	}{}

	if err := c.BindQuery(&q); err != nil {
		errors.Err(c, err)
		return
	}

	var err error
	start, end, ok := util.TimeRangeOf(q.Time)
	if !ok {
		errors.Err(c, errors.InvalidArg("time"))
		return
	}
	q.Limit, q.Offset = normalizePagination(q.Limit, q.Offset)

	messages, err := s.db.GetMessages(start, end, q.Talker, q.Limit, q.Offset)
	if err != nil {
		errors.Err(c, err)
		return
	}

	switch strings.ToLower(q.Format) {
	case "csv":
	case "json":
		// json
		c.JSON(http.StatusOK, messages)
	default:
		// plain text
		c.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Flush()

		for _, m := range messages {
			c.Writer.WriteString(m.PlainText(len(q.Talker) == 0, c.Request.Host))
			c.Writer.WriteString("\n")
			c.Writer.Flush()
		}
	}
}

func (s *Service) GetContacts(c *gin.Context) {

	q := struct {
		Key    string `form:"key"`
		Query  string `form:"query"`
		Limit  int    `form:"limit"`
		Offset int    `form:"offset"`
		Format string `form:"format"`
	}{}

	if err := c.BindQuery(&q); err != nil {
		errors.Err(c, err)
		return
	}
	q.Key = normalizeSearchKey(q.Key, q.Query)
	q.Limit, q.Offset = normalizePagination(q.Limit, q.Offset)

	list, err := s.db.GetContacts(q.Key, q.Limit, q.Offset)
	if err != nil {
		errors.Err(c, err)
		return
	}

	format := strings.ToLower(q.Format)
	switch format {
	case "json":
		// json
		c.JSON(http.StatusOK, list)
	default:
		// csv
		if format == "csv" {
			// 浏览器访问时，会下载文件
			c.Writer.Header().Set("Content-Type", "text/csv; charset=utf-8")
		} else {
			c.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Flush()

		c.Writer.WriteString("UserName,Alias,Remark,NickName\n")
		for _, contact := range list.Items {
			c.Writer.WriteString(fmt.Sprintf("%s,%s,%s,%s\n", contact.UserName, contact.Alias, contact.Remark, contact.NickName))
		}
		c.Writer.Flush()
	}
}

func (s *Service) GetChatRooms(c *gin.Context) {

	q := struct {
		Key    string `form:"key"`
		Query  string `form:"query"`
		Limit  int    `form:"limit"`
		Offset int    `form:"offset"`
		Format string `form:"format"`
	}{}

	if err := c.BindQuery(&q); err != nil {
		errors.Err(c, err)
		return
	}
	q.Key = normalizeSearchKey(q.Key, q.Query)
	q.Limit, q.Offset = normalizePagination(q.Limit, q.Offset)

	list, err := s.db.GetChatRooms(q.Key, q.Limit, q.Offset)
	if err != nil {
		errors.Err(c, err)
		return
	}
	format := strings.ToLower(q.Format)
	switch format {
	case "json":
		// json
		c.JSON(http.StatusOK, list)
	default:
		// csv
		if format == "csv" {
			// 浏览器访问时，会下载文件
			c.Writer.Header().Set("Content-Type", "text/csv; charset=utf-8")
		} else {
			c.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Flush()

		c.Writer.WriteString("Name,Remark,NickName,Owner,UserCount\n")
		for _, chatRoom := range list.Items {
			c.Writer.WriteString(fmt.Sprintf("%s,%s,%s,%s,%d\n", chatRoom.Name, chatRoom.Remark, chatRoom.NickName, chatRoom.Owner, len(chatRoom.Users)))
		}
		c.Writer.Flush()
	}
}

func (s *Service) GetSessions(c *gin.Context) {

	q := struct {
		Key    string `form:"key"`
		Query  string `form:"query"`
		Limit  int    `form:"limit"`
		Offset int    `form:"offset"`
		Format string `form:"format"`
	}{}

	if err := c.BindQuery(&q); err != nil {
		errors.Err(c, err)
		return
	}
	q.Key = normalizeSearchKey(q.Key, q.Query)
	q.Limit, q.Offset = normalizePagination(q.Limit, q.Offset)

	sessions, err := s.db.GetSessions(q.Key, q.Limit, q.Offset)
	if err != nil {
		errors.Err(c, err)
		return
	}
	format := strings.ToLower(q.Format)
	switch format {
	case "csv":
		c.Writer.Header().Set("Content-Type", "text/csv; charset=utf-8")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Flush()

		c.Writer.WriteString("UserName,NOrder,NickName,Content,NTime\n")
		for _, session := range sessions.Items {
			c.Writer.WriteString(fmt.Sprintf("%s,%d,%s,%s,%s\n", session.UserName, session.NOrder, session.NickName, strings.ReplaceAll(session.Content, "\n", "\\n"), session.NTime))
		}
		c.Writer.Flush()
	case "json":
		// json
		c.JSON(http.StatusOK, sessions)
	default:
		c.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Flush()
		for _, session := range sessions.Items {
			c.Writer.WriteString(session.PlainText(120))
			c.Writer.WriteString("\n")
		}
		c.Writer.Flush()
	}
}

func (s *Service) GetImage(c *gin.Context) {
	key := c.Param("key")
	if key == "" {
		errors.Err(c, errors.InvalidArg("key"))
		return
	}
	preferThumb := c.Query("thumbnail") == "1" || strings.EqualFold(c.Query("thumbnail"), "true")
	resolved, err := media.ResolveImage(s.ctx, s.db, key, preferThumb)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			errors.Err(c, errors.New(err, http.StatusNotFound, err.Error()))
			return
		}
		errors.Err(c, err)
		return
	}
	if c.Query("info") != "" {
		c.JSON(http.StatusOK, resolved)
		return
	}
	data, err := os.ReadFile(resolved.Path)
	if err != nil {
		errors.Err(c, err)
		return
	}
	c.Data(http.StatusOK, resolved.MimeType, data)
}

func (s *Service) GetVideo(c *gin.Context) {
	s.GetMedia(c, "video")
}

func (s *Service) GetFile(c *gin.Context) {
	s.GetMedia(c, "file")
}
func (s *Service) GetVoice(c *gin.Context) {
	s.GetMedia(c, "voice")
}

func (s *Service) GetMedia(c *gin.Context, _type string) {
	key := c.Param("key")
	if key == "" {
		errors.Err(c, errors.InvalidArg(key))
		return
	}

	media, err := s.db.GetMedia(_type, key)
	if err != nil {
		errors.Err(c, err)
		return
	}

	if c.Query("info") != "" {
		c.JSON(http.StatusOK, media)
		return
	}

	switch media.Type {
	case "voice":
		s.HandleVoice(c, media.Data)
	default:
		c.Redirect(http.StatusFound, "/data/"+media.Path)
	}

}

func (s *Service) GetMediaData(c *gin.Context) {
	absolutePath, err := s.resolveMediaPath(c.Param("path"))
	if err != nil {
		errors.Err(c, err)
		return
	}

	if _, err := os.Stat(absolutePath); os.IsNotExist(err) {
		errors.Err(c, errors.New(nil, http.StatusNotFound, "file not found"))
		return
	}

	ext := strings.ToLower(filepath.Ext(absolutePath))
	switch {
	case ext == ".dat":
		s.HandleDatFile(c, absolutePath)
	default:
		// 直接返回文件
		c.File(absolutePath)
	}

}

func (s *Service) HandleDatFile(c *gin.Context, path string) {

	b, err := os.ReadFile(path)
	if err != nil {
		errors.Err(c, err)
		return
	}
	out, ext, err := dat2img.Dat2Image(b)
	if err != nil {
		log.Warn().Err(err).Str("path", path).Msg("Failed to decrypt WeChat dat image")
		errors.Err(c, err)
		return
	}

	switch ext {
	case "jpg":
		c.Data(http.StatusOK, "image/jpeg", out)
	case "png":
		c.Data(http.StatusOK, "image/png", out)
	case "gif":
		c.Data(http.StatusOK, "image/gif", out)
	case "bmp":
		c.Data(http.StatusOK, "image/bmp", out)
	case "webp":
		c.Data(http.StatusOK, "image/webp", out)
	default:
		c.Data(http.StatusOK, dat2img.ExtToMime(ext), out)
	}
}

func (s *Service) HandleVoice(c *gin.Context, data []byte) {
	out, err := silk.Silk2MP3(data)
	if err != nil {
		c.Data(http.StatusOK, "audio/silk", data)
		return
	}
	c.Data(http.StatusOK, "audio/mp3", out)
}

func normalizePagination(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		limit = MaxQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func normalizeSearchKey(key, query string) string {
	key = strings.TrimSpace(key)
	if key != "" {
		return key
	}
	return strings.TrimSpace(query)
}

func (s *Service) resolveMediaPath(requestPath string) (string, error) {
	if strings.TrimSpace(s.ctx.DataDir) == "" {
		return "", errors.InvalidArg("data_dir")
	}

	rawPath := strings.TrimSpace(requestPath)
	relativePath := strings.TrimPrefix(rawPath, "/")
	relativePath = filepath.Clean(relativePath)
	if relativePath == "" || relativePath == "." || relativePath == ".." {
		return "", invalidMediaPath(rawPath, "empty path")
	}

	if filepath.IsAbs(relativePath) || filepath.VolumeName(relativePath) != "" {
		return "", invalidMediaPath(rawPath, "absolute path is not allowed")
	}
	if strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
		return "", invalidMediaPath(rawPath, "parent path traversal detected")
	}

	parts := strings.Split(relativePath, string(filepath.Separator))
	if len(parts) == 0 {
		return "", invalidMediaPath(rawPath, "invalid path segments")
	}
	if _, ok := mediaRootWhitelist[parts[0]]; !ok {
		return "", invalidMediaPath(rawPath, "non-whitelisted media root")
	}

	dataDirAbs, err := filepath.Abs(s.ctx.DataDir)
	if err != nil {
		return "", errors.InvalidArg("data_dir")
	}
	dataDirResolved := dataDirAbs
	if resolved, resolveErr := filepath.EvalSymlinks(dataDirAbs); resolveErr == nil {
		dataDirResolved = resolved
	}

	targetAbs, err := filepath.Abs(filepath.Join(dataDirAbs, relativePath))
	if err != nil {
		return "", invalidMediaPath(rawPath, "path resolution failed")
	}

	rel, err := filepath.Rel(dataDirAbs, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", invalidMediaPath(rawPath, "path escapes data directory")
	}

	if resolvedAbs, err := filepath.EvalSymlinks(targetAbs); err == nil {
		resolvedRel, relErr := filepath.Rel(dataDirResolved, resolvedAbs)
		if relErr != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
			return "", invalidMediaPath(rawPath, "symlink escape detected")
		}
	}

	return targetAbs, nil
}

func invalidMediaPath(path string, reason string) error {
	log.Warn().Str("path", path).Str("reason", reason).Msg("Rejected media path")
	return errors.InvalidArg("path")
}
