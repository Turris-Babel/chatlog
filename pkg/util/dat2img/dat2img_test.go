package dat2img

import (
	"bytes"
	"crypto/aes"
	"encoding/binary"
	"testing"
)

func encryptAESECB(plain, key []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	for bs := 0; bs < len(padded); bs += aes.BlockSize {
		block.Encrypt(out[bs:bs+aes.BlockSize], padded[bs:bs+aes.BlockSize])
	}
	return out
}

func buildV4Dat(hdr []byte, aesKey []byte, xorKey byte, plain []byte) []byte {
	aesLen := len(plain)
	if aesLen > 1024 {
		aesLen = 1024
	}
	xorLen := len(plain) - aesLen
	var buf bytes.Buffer
	buf.Write(hdr)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(aesLen))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(xorLen))
	buf.WriteByte(0x01)
	buf.Write(encryptAESECB(plain[:aesLen], aesKey))
	for _, b := range plain[aesLen:] {
		buf.WriteByte(b ^ xorKey)
	}
	return buf.Bytes()
}

func TestDat2ImageV4V1AndV2(t *testing.T) {
	// Synthetic JPEG payload > 1024 bytes
	plain := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x42}, 1200)...)
	plain = append(plain, 0xFF, 0xD9)

	// V1
	SetV4V2Keys("0123456789abcdef", 0x2D, true)
	v1Dat := buildV4Dat(V4DatHeader, V4V1AESKey, 0x2D, plain)
	gotV1, extV1, err := Dat2Image(v1Dat)
	if err != nil {
		t.Fatalf("V1 decrypt failed: %v", err)
	}
	if extV1 != "jpg" || !bytes.Equal(gotV1, plain) {
		t.Fatalf("V1 mismatch: ext=%s len=%d want=%d", extV1, len(gotV1), len(plain))
	}

	// V2
	v2Key := []byte("793ac4878ec3a810")
	SetV4V2Keys(string(v2Key), 0x2D, true)
	v2Dat := buildV4Dat(V4DatHeader2, v2Key, 0x2D, plain)
	gotV2, extV2, err := Dat2Image(v2Dat)
	if err != nil {
		t.Fatalf("V2 decrypt failed: %v", err)
	}
	if extV2 != "jpg" || !bytes.Equal(gotV2, plain) {
		t.Fatalf("V2 mismatch: ext=%s len=%d want=%d", extV2, len(gotV2), len(plain))
	}
}

func TestDat2ImageV4V2AutoRefreshHook(t *testing.T) {
	plain := append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, bytes.Repeat([]byte{0x11}, 64)...)
	realKey := "abcdef0123456789"
	v2Dat := buildV4Dat(V4DatHeader2, []byte(realKey), 0x2D, plain)

	// Configure wrong key initially, register refresher returning realKey
	SetV4V2Keys("0000000000000000", 0x37, true)
	called := 0
	SetV2KeyRefresher(func() (string, byte, error) {
		called++
		return realKey + "0000000000000000", 0x2D, nil
	})
	defer SetV2KeyRefresher(nil)

	got, ext, err := Dat2Image(v2Dat)
	if err != nil {
		t.Fatalf("V2 auto-refresh decrypt failed: %v", err)
	}
	if called != 1 || ext != "png" || !bytes.Equal(got, plain) {
		t.Fatalf("unexpected result: called=%d ext=%s match=%v", called, ext, bytes.Equal(got, plain))
	}
}
