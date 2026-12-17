//go:build !darwin

package dat2img

import "fmt"

// ExtractWeChatV4V2ImageKeys is currently only supported on macOS (darwin).
func ExtractWeChatV4V2ImageKeys(dataDir string, pid int) (string, byte, error) {
	return "", 0, fmt.Errorf("lldb WeChat V2 image key extraction is only supported on macOS")
}
