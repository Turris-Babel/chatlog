package dat2img

// Implementation based on:
// - https://github.com/tujiaw/wechat_dat_to_image
// - https://github.com/LC044/WeChatMsg/blob/6535ed0/wxManager/decrypt/decrypt_dat.py
// Extended with WeChat v4 V2 (070856320807), WXGF/HEVC decoding, and macOS lldb key extraction.

import (
	"bytes"
	"crypto/aes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Format defines the header and extension for different image types.
type Format struct {
	Header []byte
	Ext    string
}

var (
	// Common image format definitions
	JPG     = Format{Header: []byte{0xFF, 0xD8, 0xFF}, Ext: "jpg"}
	PNG     = Format{Header: []byte{0x89, 0x50, 0x4E, 0x47}, Ext: "png"}
	GIF     = Format{Header: []byte{0x47, 0x49, 0x46, 0x38}, Ext: "gif"}
	TIFF    = Format{Header: []byte{0x49, 0x49, 0x2A, 0x00}, Ext: "tiff"}
	TIFFBE  = Format{Header: []byte{0x4D, 0x4D, 0x00, 0x2A}, Ext: "tiff"}
	BMP     = Format{Header: []byte{0x42, 0x4D}, Ext: "bmp"}
	WEBP    = Format{Header: []byte("RIFF"), Ext: "webp"}
	WXGF    = Format{Header: []byte("wxgf"), Ext: "wxgf"}
	Formats = []Format{JPG, PNG, GIF, TIFF, TIFFBE, BMP, WEBP, WXGF}

	// WeChat v4 related constants
	V4XorKey     byte = 0x37                                       // Default XOR key for WeChat v4 dat files
	V4DatHeader       = []byte{0x07, 0x08, 0x56, 0x31, 0x08, 0x07} // WeChat v4 V1 dat file header
	V4DatHeader2      = []byte{0x07, 0x08, 0x56, 0x32, 0x08, 0x07} // WeChat v4 V2 dat file header
	V4V1AESKey        = []byte("cfcd208495d565ef")                 // Hardcoded V1 AES-128-ECB key
	JpgTail           = []byte{0xFF, 0xD9}                         // JPG file tail marker

	keyMu           sync.RWMutex
	v4V2AESKey      []byte
	v4XorKeySet     bool
	v2KeyRefresher  func() (string, byte, error)
	refreshInFlight sync.Mutex
)

// SetV4V2Keys configures the WeChat v4 V2 AES-128 key (16 ASCII bytes, or 32-char hex whose first 16 bytes are used)
// and optional XOR key byte.
func SetV4V2Keys(aesKey string, xorKey byte, hasXor bool) {
	keyMu.Lock()
	defer keyMu.Unlock()
	aesKey = strings.TrimSpace(aesKey)
	if len(aesKey) >= aes.BlockSize {
		v4V2AESKey = []byte(aesKey[:aes.BlockSize])
	}
	if hasXor {
		V4XorKey = xorKey
		v4XorKeySet = true
	}
}

// SetV4XorKey updates the WeChat v4 XOR key in a thread-safe manner.
func SetV4XorKey(xorKey byte) {
	keyMu.Lock()
	defer keyMu.Unlock()
	V4XorKey = xorKey
	v4XorKeySet = true
}

// GetV4V2Keys returns the active V2 AES key (16 bytes) and XOR key.
func GetV4V2Keys() ([]byte, byte) {
	keyMu.RLock()
	aesKey := append([]byte(nil), v4V2AESKey...)
	xorKey := V4XorKey
	keyMu.RUnlock()

	if envAES := strings.TrimSpace(os.Getenv("CHATLOG_IMAGE_AES_KEY")); len(envAES) >= aes.BlockSize {
		aesKey = []byte(envAES[:aes.BlockSize])
	}
	if envXor := strings.TrimSpace(os.Getenv("CHATLOG_IMAGE_XOR_KEY")); envXor != "" {
		if value, err := strconv.ParseUint(envXor, 0, 8); err == nil {
			xorKey = byte(value)
		}
	}
	return aesKey, xorKey
}

// SetV2KeyRefresher registers a callback (e.g. macOS lldb extractor) that can dynamically refresh
// WeChat v4 V2 AES/XOR keys when missing or rotated.
func SetV2KeyRefresher(fn func() (string, byte, error)) {
	keyMu.Lock()
	defer keyMu.Unlock()
	v2KeyRefresher = fn
}

func detectImageFormat(data []byte) string {
	for _, format := range Formats {
		if len(data) < len(format.Header) || !bytes.Equal(data[:len(format.Header)], format.Header) {
			continue
		}
		if format.Ext == "webp" && (len(data) < 12 || !bytes.Equal(data[8:12], []byte("WEBP"))) {
			continue
		}
		return format.Ext
	}
	return ""
}

// Dat2Image converts WeChat dat file data to image data.
// Returns the decoded image data, file extension, and any error encountered.
func Dat2Image(data []byte) ([]byte, string, error) {
	if len(data) < 4 {
		return nil, "", fmt.Errorf("data length is too short: %d", len(data))
	}

	// Already plaintext image or wxgf?
	if plainExt := detectImageFormat(data); plainExt != "" {
		if plainExt == "wxgf" {
			return DecodeWXGF(data)
		}
		return data, plainExt, nil
	}

	// Check if this is a WeChat v4 dat file (V1 or V2)
	if len(data) >= 6 && (bytes.Equal(data[:6], V4DatHeader) || bytes.Equal(data[:6], V4DatHeader2)) {
		return Dat2ImageV4(data)
	}

	// For older WeChat v3 versions, use single-byte XOR decryption
	findFormat := func(data []byte, header []byte) bool {
		if len(data) < len(header) {
			return false
		}
		xorBit := data[0] ^ header[0]
		for i := 0; i < len(header); i++ {
			if data[i]^header[i] != xorBit {
				return false
			}
		}
		return true
	}

	var xorBit byte
	var found bool
	var ext string
	for _, format := range Formats {
		if format.Ext == "wxgf" || format.Ext == "webp" {
			continue
		}
		if found = findFormat(data, format.Header); found {
			xorBit = data[0] ^ format.Header[0]
			ext = format.Ext
			break
		}
	}

	if !found {
		return nil, "", fmt.Errorf("unknown image type: %x %x", data[0], data[1])
	}

	out := make([]byte, len(data))
	for i := range data {
		out[i] = data[i] ^ xorBit
	}

	return out, ext, nil
}

// calculateXorKeyV4 calculates the XOR key for WeChat v4 dat files
// by analyzing the file tail against known JPG ending bytes (FF D9).
func calculateXorKeyV4(data []byte) (byte, error) {
	if len(data) < 2 {
		return 0, fmt.Errorf("data too short to calculate XOR key")
	}

	fileTail := data[len(data)-2:]
	k0 := fileTail[0] ^ JpgTail[0]
	k1 := fileTail[1] ^ JpgTail[1]
	if k0 == k1 {
		return k0, nil
	}
	return k0, fmt.Errorf("inconsistent XOR key, tail yields 0x%x/0x%x", k0, k1)
}

// ScanAndSetXorKey scans a directory for "_t.dat" files (both V1 and V2) to calculate and set
// the global XOR key for WeChat v4 dat files using majority voting.
func ScanAndSetXorKey(dirPath string) (byte, error) {
	if strings.TrimSpace(dirPath) == "" {
		_, xorKey := GetV4V2Keys()
		return xorKey, nil
	}

	votes := make(map[byte]int)
	checked := 0
	const maxSamples = 60

	err := filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(info.Name(), "_t.dat") {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil || len(data) < 15 {
			return nil
		}
		if !bytes.Equal(data[:6], V4DatHeader) && !bytes.Equal(data[:6], V4DatHeader2) {
			return nil
		}

		xorEncryptLen := binary.LittleEndian.Uint32(data[10:14])
		fileData := data[15:]
		if xorEncryptLen == 0 || uint64(xorEncryptLen) > uint64(len(fileData)) {
			return nil
		}

		xorData := fileData[len(fileData)-int(xorEncryptLen):]
		checked++
		if key, err := calculateXorKeyV4(xorData); err == nil {
			votes[key]++
			if votes[key] >= 8 && checked >= 12 {
				return filepath.SkipAll
			}
		}
		if checked >= maxSamples {
			return filepath.SkipAll
		}
		return nil
	})

	if err != nil && err != filepath.SkipAll {
		_, cur := GetV4V2Keys()
		return cur, fmt.Errorf("error scanning directory: %v", err)
	}

	if len(votes) == 0 {
		_, cur := GetV4V2Keys()
		return cur, fmt.Errorf("no valid V4 _t.dat thumbnail found under %s", dirPath)
	}

	var bestKey byte
	bestCount := -1
	for k, c := range votes {
		if c > bestCount {
			bestKey = k
			bestCount = c
		}
	}
	SetV4XorKey(bestKey)
	return bestKey, nil
}

// Dat2ImageV4 processes WeChat v4 V1/V2 dat image files.
func Dat2ImageV4(data []byte) ([]byte, string, error) {
	if len(data) < 15 {
		return nil, "", fmt.Errorf("data length is too short for WeChat v4 format: %d", len(data))
	}

	isV2 := bytes.Equal(data[:6], V4DatHeader2)
	aesKey, xorKey := GetV4V2Keys()
	if !isV2 {
		aesKey = V4V1AESKey
	}

	tryRefresh := func() ([]byte, byte, error) {
		keyMu.RLock()
		refresher := v2KeyRefresher
		keyMu.RUnlock()
		if refresher == nil {
			return nil, xorKey, fmt.Errorf("CHATLOG_IMAGE_AES_KEY / img_aes_key is required for WeChat v4 V2 images")
		}
		refreshInFlight.Lock()
		defer refreshInFlight.Unlock()
		// Re-check if another goroutine already refreshed the key while we waited.
		curAES, curXor := GetV4V2Keys()
		if len(curAES) == aes.BlockSize && !bytes.Equal(curAES, aesKey) {
			return curAES, curXor, nil
		}
		newAESFull, newXor, err := refresher()
		if err != nil {
			return nil, xorKey, err
		}
		SetV4V2Keys(newAESFull, newXor, true)
		refreshedAES, refreshedXor := GetV4V2Keys()
		return refreshedAES, refreshedXor, nil
	}

	if isV2 && len(aesKey) != aes.BlockSize {
		var err error
		aesKey, xorKey, err = tryRefresh()
		if err != nil {
			return nil, "", err
		}
	}

	out, ext, err := decryptV4WithKeys(data, aesKey, xorKey)
	if err != nil && isV2 {
		// Key may have rotated after WeChat relogin; try refreshing once via lldb.
		if refreshedAES, refreshedXor, rerr := tryRefresh(); rerr == nil && len(refreshedAES) == aes.BlockSize {
			out, ext, err = decryptV4WithKeys(data, refreshedAES, refreshedXor)
		}
	}
	if err != nil {
		return nil, "", err
	}

	if ext == "wxgf" {
		return DecodeWXGF(out)
	}
	return out, ext, nil
}

func decryptV4WithKeys(data, aesKey []byte, xorKey byte) ([]byte, string, error) {
	if len(aesKey) != aes.BlockSize {
		return nil, "", fmt.Errorf("AES-128 key must be 16 bytes, got %d", len(aesKey))
	}

	aesEncryptLen := binary.LittleEndian.Uint32(data[6:10])
	xorEncryptLen := binary.LittleEndian.Uint32(data[10:14])
	fileData := data[15:]

	var aesEncryptLen0 int
	if aesEncryptLen > 0 {
		aesEncryptLen0 = int((aesEncryptLen/16)*16 + 16)
		if aesEncryptLen0 > len(fileData) {
			aesEncryptLen0 = (len(fileData) / 16) * 16
		}
	}

	var result []byte
	if aesEncryptLen0 > 0 {
		aesDecryptedData, err := decryptAESECB(fileData[:aesEncryptLen0], aesKey)
		if err != nil {
			return nil, "", fmt.Errorf("AES decrypt error: %v", err)
		}
		if len(aesDecryptedData) > int(aesEncryptLen) {
			result = append(result, aesDecryptedData[:aesEncryptLen]...)
		} else {
			result = append(result, aesDecryptedData...)
		}
	}

	middleStart := aesEncryptLen0
	middleEnd := len(fileData)
	if int(xorEncryptLen) <= len(fileData) {
		middleEnd = len(fileData) - int(xorEncryptLen)
	}
	if middleEnd < middleStart {
		middleEnd = middleStart
	}
	if middleStart < middleEnd {
		result = append(result, fileData[middleStart:middleEnd]...)
	}

	if xorEncryptLen > 0 && middleEnd < len(fileData) {
		xorData := fileData[middleEnd:]
		xorDecrypted := make([]byte, len(xorData))
		for i := range xorData {
			xorDecrypted[i] = xorData[i] ^ xorKey
		}
		result = append(result, xorDecrypted...)
	}

	imgType := detectImageFormat(result)
	if imgType == "" {
		headLen := 8
		if len(result) < headLen {
			headLen = len(result)
		}
		return nil, "", fmt.Errorf("unknown image type after decryption (head=%x)", result[:headLen])
	}
	return result, imgType, nil
}

// decryptAESECB decrypts data using AES in ECB mode.
func decryptAESECB(data, key []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	cipher, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("data length %d is not a multiple of block size", len(data))
	}

	decrypted := make([]byte, len(data))
	for bs, be := 0, aes.BlockSize; bs < len(data); bs, be = bs+aes.BlockSize, be+aes.BlockSize {
		cipher.Decrypt(decrypted[bs:be], data[bs:be])
	}

	// Remove valid PKCS#7 padding
	padding := int(decrypted[len(decrypted)-1])
	if padding > 0 && padding <= aes.BlockSize {
		valid := true
		for i := len(decrypted) - padding; i < len(decrypted); i++ {
			if decrypted[i] != byte(padding) {
				valid = false
				break
			}
		}
		if valid {
			return decrypted[:len(decrypted)-padding], nil
		}
	}

	return decrypted, nil
}
