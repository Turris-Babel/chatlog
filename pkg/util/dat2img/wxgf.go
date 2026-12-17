package dat2img

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"strings"
	"time"
)

func findFFmpeg() (string, error) {
	for _, candidate := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("ffmpeg not found in PATH or Homebrew; required to decode WeChat wxgf images")
	}
	return path, nil
}

// DecodeWXGF decodes a WeChat wxgf container (HEVC Annex-B bitstream) into a full-resolution PNG.
// Falls back to embedded JPEG extraction if no HEVC start code is present.
func DecodeWXGF(data []byte) ([]byte, string, error) {
	start := -1
	for _, marker := range [][]byte{
		{0x00, 0x00, 0x00, 0x01, 0x40, 0x01}, // HEVC VPS
		{0x00, 0x00, 0x00, 0x01, 0x42, 0x01}, // HEVC SPS
		{0x00, 0x00, 0x01, 0x40, 0x01},       // 3-byte start code VPS
	} {
		if idx := bytes.Index(data, marker); idx != -1 {
			start = idx
			break
		}
	}

	if start != -1 {
		ffmpeg, err := findFFmpeg()
		if err != nil {
			return nil, "", err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		cmd := exec.CommandContext(
			ctx,
			ffmpeg,
			"-hide_banner",
			"-loglevel", "error",
			"-f", "hevc",
			"-i", "pipe:0",
			"-frames:v", "1",
			"-f", "image2pipe",
			"-vcodec", "png",
			"pipe:1",
		)
		cmd.Stdin = bytes.NewReader(data[start:])
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, "", fmt.Errorf("ffmpeg wxgf decode failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
		}
		out := stdout.Bytes()
		if len(out) >= 8 && bytes.Equal(out[:8], []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}) {
			return out, "png", nil
		}
		return nil, "", fmt.Errorf("ffmpeg produced non-PNG output (%d bytes)", len(out))
	}

	// Fallback: embedded JPEG preview
	jStart := bytes.Index(data, JPG.Header)
	jEnd := bytes.LastIndex(data, JpgTail)
	if jStart != -1 && jEnd > jStart {
		return data[jStart : jEnd+2], "jpg", nil
	}

	return nil, "", fmt.Errorf("wxgf container contains neither HEVC Annex-B bitstream nor embedded JPEG")
}

// ExtToMime maps a decoded image extension to its standard MIME type.
func ExtToMime(ext string) string {
	switch strings.ToLower(ext) {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "bmp":
		return "image/bmp"
	case "webp":
		return "image/webp"
	case "tiff":
		return "image/tiff"
	default:
		return "application/octet-stream"
	}
}

// ParseDimensions returns image width and height if decodable by the standard library.
func ParseDimensions(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// CompressForInline ensures an image payload fits within maxBytes for MCP ImageContent transport.
// Returns (bytes, mimeType). Leaves full-res file on disk untouched.
func CompressForInline(imgPath string, raw []byte, mimeType string, maxBytes int) ([]byte, string) {
	if len(raw) <= maxBytes && (mimeType == "image/png" || mimeType == "image/jpeg" || mimeType == "image/webp" || mimeType == "image/gif") {
		return raw, mimeType
	}
	ffmpeg, err := findFFmpeg()
	if err != nil {
		return raw, mimeType
	}
	type profile struct {
		vf string
		q  string
	}
	profiles := []profile{
		{vf: "scale='min(1600,iw)':'min(1600,ih)':force_original_aspect_ratio=decrease", q: "4"},
		{vf: "scale='min(1200,iw)':'min(1200,ih)':force_original_aspect_ratio=decrease", q: "6"},
	}
	for _, p := range profiles {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.CommandContext(
			ctx,
			ffmpeg,
			"-hide_banner",
			"-loglevel", "error",
			"-i", imgPath,
			"-vf", p.vf,
			"-frames:v", "1",
			"-q:v", p.q,
			"-f", "image2pipe",
			"-vcodec", "mjpeg",
			"pipe:1",
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		cancel()
		if err == nil && out.Len() > 0 && out.Len() <= maxBytes {
			return out.Bytes(), "image/jpeg"
		}
	}
	return raw, mimeType
}
