//go:build darwin

package dat2img

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultWeChatDylibPath = "/Applications/WeChat.app/Contents/Resources/wechat.dylib"
	v1KeyMarker            = "cfcd208495d565ef66e7dff9f98764da"
)

var hex32Re = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// WeChatV2Offsets holds dynamically discovered arm64 offsets inside wechat.dylib.
type WeChatV2Offsets struct {
	MgrGlobalVM   uint64 `json:"mgr_global_vm"`
	VTableSlotOff uint64 `json:"vtable_slot_off"`
	SvcKeyStrOff  uint64 `json:"svc_key_str_off"`
	XorMaskVM     uint64 `json:"xor_mask_vm"`
	GetServiceVM  uint64 `json:"get_service_vm"`
	GetAESKeyVM   uint64 `json:"get_aes_key_vm"`
}

func signExtend(val uint64, bits uint) int64 {
	shift := 64 - bits
	return int64(val<<shift) >> shift
}

func decodeADRP(insn uint32, pc uint64) (rd uint32, page uint64, ok bool) {
	if (insn & 0x9F000000) != 0x90000000 {
		return 0, 0, false
	}
	rd = insn & 0x1F
	immlo := uint64((insn >> 29) & 0x3)
	immhi := uint64((insn >> 5) & 0x7FFFF)
	imm := signExtend((immhi<<2)|immlo, 21)
	page = uint64(int64(pc&^0xFFF) + (imm << 12))
	return rd, page, true
}

func decodeBL(insn uint32, pc uint64) (uint64, bool) {
	if (insn & 0xFC000000) != 0x94000000 {
		return 0, false
	}
	imm26 := signExtend(uint64(insn&0x03FFFFFF), 26)
	return uint64(int64(pc) + (imm26 << 2)), true
}

// DiscoverWeChatV2Offsets statically analyzes wechat.dylib (arm64 slice) starting from the
// hardcoded V1 key string to find the exact runtime offsets without hardcoding version numbers.
func DiscoverWeChatV2Offsets(dylibPath string) (*WeChatV2Offsets, error) {
	if dylibPath == "" {
		dylibPath = defaultWeChatDylibPath
	}

	var mf *macho.File
	if fat, err := macho.OpenFat(dylibPath); err == nil {
		defer fat.Close()
		for _, arch := range fat.Arches {
			if arch.Cpu == macho.CpuArm64 {
				mf = arch.File
				break
			}
		}
		if mf == nil {
			return nil, fmt.Errorf("arm64 slice not found in %s", dylibPath)
		}
	} else {
		single, err := macho.Open(dylibPath)
		if err != nil {
			return nil, fmt.Errorf("open wechat.dylib: %w", err)
		}
		defer single.Close()
		if single.Cpu != macho.CpuArm64 {
			return nil, fmt.Errorf("wechat.dylib is not arm64")
		}
		mf = single
	}

	textSect := mf.Section("__text")
	cstrSect := mf.Section("__cstring")
	if textSect == nil || cstrSect == nil {
		return nil, fmt.Errorf("missing __text or __cstring section in %s", dylibPath)
	}

	cstrData, err := cstrSect.Data()
	if err != nil {
		return nil, fmt.Errorf("read __cstring: %w", err)
	}
	idx := bytes.Index(cstrData, []byte(v1KeyMarker))
	if idx < 0 {
		return nil, fmt.Errorf("V1 key marker not found in wechat.dylib __cstring")
	}
	v1VM := cstrSect.Addr + uint64(idx)
	v1Page := v1VM &^ 0xFFF

	textData, err := io.ReadAll(textSect.Open())
	if err != nil {
		return nil, fmt.Errorf("read __text: %w", err)
	}
	numInsns := len(textData) / 4
	insns := make([]uint32, numInsns)
	for i := 0; i < numInsns; i++ {
		insns[i] = binary.LittleEndian.Uint32(textData[i*4 : i*4+4])
	}

	readInsns := func(vm uint64, count int) ([]uint32, error) {
		if vm < textSect.Addr {
			return nil, fmt.Errorf("address 0x%x below __text", vm)
		}
		baseIdx := int((vm - textSect.Addr) / 4)
		if baseIdx < 0 || baseIdx+count > len(insns) {
			return nil, fmt.Errorf("address 0x%x out of __text bounds", vm)
		}
		return insns[baseIdx : baseIdx+count], nil
	}

	// 1. Find ADRP+ADD xref to v1VM inside GetImageAesKey
	var xrefPC uint64
	for i, insn := range insns {
		if (insn & 0x9F000000) != 0x90000000 {
			continue
		}
		pc := textSect.Addr + uint64(i*4)
		rd, page, ok := decodeADRP(insn, pc)
		if !ok || page != v1Page {
			continue
		}
		limit := i + 8
		if limit > len(insns) {
			limit = len(insns)
		}
		for j := i + 1; j < limit; j++ {
			ni := insns[j]
			if (ni & 0xFF800000) == 0x91000000 { // ADD Xd, Xn, #imm12
				rn := (ni >> 5) & 0x1F
				imm12 := uint64((ni >> 10) & 0xFFF)
				if rn == rd && (v1Page+imm12) == v1VM {
					xrefPC = pc
					break
				}
			}
		}
		if xrefPC != 0 {
			break
		}
	}
	if xrefPC == 0 {
		return nil, fmt.Errorf("ADRP+ADD xref to V1 key marker not found")
	}

	// 2. Walk backwards in GetImageAesKey to locate BL GetService + BL Service::GetAesKey
	winStart := textSect.Addr
	if xrefPC > textSect.Addr+0x400 {
		winStart = xrefPC - 0x400
	}
	win, err := readInsns(winStart, int((xrefPC-winStart)/4))
	if err != nil {
		return nil, err
	}
	var getServiceVM, getAESKeyVM uint64
	for k := 0; k+3 < len(win); k++ {
		pc0 := winStart + uint64(k*4)
		t1, ok1 := decodeBL(win[k], pc0)
		if !ok1 {
			continue
		}
		i1, i2, i3 := win[k+1], win[k+2], win[k+3]
		isLdrX0Sp := (i1 & 0xFFC003FF) == 0xF94003E0
		isMovX8 := (i2 & 0xFFE0FFFF) == 0xAA0003E8
		t2, ok2 := decodeBL(i3, pc0+12)
		if isLdrX0Sp && isMovX8 && ok2 {
			getServiceVM = t1
			getAESKeyVM = t2
		}
	}
	if getServiceVM == 0 || getAESKeyVM == 0 {
		return nil, fmt.Errorf("failed to locate GetService / Service::GetAesKey calls")
	}

	// 3. In GetService: decode mgr global address and vtable slot offset
	gsInsns, err := readInsns(getServiceVM, 16)
	if err != nil {
		return nil, err
	}
	var mgrGlobalVM, vtableSlotOff uint64
	adrpRegs := make(map[uint32]uint64)
	for k, insn := range gsInsns {
		pc := getServiceVM + uint64(k*4)
		if rd, page, ok := decodeADRP(insn, pc); ok {
			adrpRegs[rd] = page
		} else if (insn & 0xFFC00000) == 0xF9400000 { // LDR Xt, [Xn, #pimm*8]
			rn := (insn >> 5) & 0x1F
			pimm := uint64((insn>>10)&0xFFF) * 8
			if page, ok := adrpRegs[rn]; ok && mgrGlobalVM == 0 {
				mgrGlobalVM = page + pimm
			} else if mgrGlobalVM != 0 && pimm > 0 && vtableSlotOff == 0 {
				vtableSlotOff = pimm
			}
		}
	}
	if mgrGlobalVM == 0 || vtableSlotOff == 0 {
		return nil, fmt.Errorf("failed to decode mgr global or vtable slot in GetService")
	}

	// 4. In Service::GetAesKey: decode std::string offset and 32-byte XOR mask address
	gaInsns, err := readInsns(getAESKeyVM, 64)
	if err != nil {
		return nil, err
	}
	var svcKeyStrOff, xorMaskVM uint64
	adrpRegs = make(map[uint32]uint64)
	for k, insn := range gaInsns {
		pc := getAESKeyVM + uint64(k*4)
		if rd, page, ok := decodeADRP(insn, pc); ok {
			adrpRegs[rd] = page
			continue
		}
		if (insn&0xFFC00000) == 0x39C00000 && svcKeyStrOff == 0 { // LDRSB Wt, [Xn, #pimm]
			rn := (insn >> 5) & 0x1F
			pimm := uint64((insn >> 10) & 0xFFF)
			if rn == 0 && pimm >= 0x17 {
				svcKeyStrOff = pimm - 0x17
			}
		}
		// Match LDR Q0, [Xn, #pimm*16] followed within 4 insns by LDR Q1, [Xn, #(pimm+1)*16]
		if (insn&0xFFC0001F) == 0x3DC00000 && xorMaskVM == 0 {
			rn := (insn >> 5) & 0x1F
			pimmIdx := (insn >> 10) & 0xFFF
			if page, ok := adrpRegs[rn]; ok {
				for m := 1; m < 5 && k+m < len(gaInsns); m++ {
					ni := gaInsns[k+m]
					if (ni&0xFFC0001F) == 0x3DC00001 &&
						((ni>>5)&0x1F) == rn &&
						((ni>>10)&0xFFF) == pimmIdx+1 {
						xorMaskVM = page + uint64(pimmIdx)*16
						break
					}
				}
			}
		}
		if (insn&0x1F000000) == 0x11000000 || (insn&0x1F000000) == 0x0A000000 ||
			(insn&0x1F000000) == 0x1A000000 || (insn&0x1F000000) == 0x12000000 {
			delete(adrpRegs, insn&0x1F)
		}
	}
	if svcKeyStrOff == 0 || xorMaskVM == 0 {
		return nil, fmt.Errorf("failed to decode key string offset or XOR mask in Service::GetAesKey")
	}

	return &WeChatV2Offsets{
		MgrGlobalVM:   mgrGlobalVM,
		VTableSlotOff: vtableSlotOff,
		SvcKeyStrOff:  svcKeyStrOff,
		XorMaskVM:     xorMaskVM,
		GetServiceVM:  getServiceVM,
		GetAESKeyVM:   getAESKeyVM,
	}, nil
}

func findWeChatPID() (int, error) {
	out, err := exec.Command("/usr/bin/pgrep", "-x", "WeChat").Output()
	if err != nil {
		return 0, fmt.Errorf("WeChat process is not running (pgrep failed: %w)", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if pid, err := strconv.Atoi(line); err == nil && pid > 0 {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("WeChat process not found")
}

// ExtractWeChatV4V2ImageKeys uses lldb read-only attach to extract and verify the live
// WeChat v4 V2 image AES key (32-char hex string, first 16 ASCII bytes used for AES-128-ECB)
// and detects the XOR key byte from local _t.dat thumbnails.
func ExtractWeChatV4V2ImageKeys(dataDir string, pid int) (string, byte, error) {
	offsets, err := DiscoverWeChatV2Offsets(defaultWeChatDylibPath)
	if err != nil {
		return "", 0, err
	}
	if pid <= 0 {
		pid, err = findWeChatPID()
		if err != nil {
			return "", 0, err
		}
	}

	offsetsJSON, err := json.Marshal(offsets)
	if err != nil {
		return "", 0, err
	}

	tmpDir, err := os.MkdirTemp("", "chatlog-lldb-*")
	if err != nil {
		return "", 0, err
	}
	defer os.RemoveAll(tmpDir)

	pyScript := fmt.Sprintf(`
import json, lldb, struct

OFFSETS = json.loads(%q)

def read_bytes(process, addr, n):
    err = lldb.SBError()
    data = process.ReadMemory(addr, n, err)
    if not err.Success() or data is None or len(data) != n:
        raise RuntimeError(f"ReadMemory failed at {hex(addr)} ({n}): {err}")
    return data

def read_u64(process, addr):
    return struct.unpack("<Q", read_bytes(process, addr, 8))[0]

def read_libcpp_string(process, addr):
    raw = read_bytes(process, addr, 24)
    tag = raw[23]
    if tag & 0x80:
        ptr, length, _cap = struct.unpack("<QQQ", raw)
        if length > 4096:
            raise RuntimeError(f"unexpected std::string length {length}")
        return read_bytes(process, ptr, length)
    return raw[:tag]

def decode_svc_offset(insns):
    for insn in insns:
        if (insn & 0xFFE00FE0) == 0x3CC00000:  # LDUR Qt, [X0, #simm9]
            imm9 = (insn >> 12) & 0x1FF
            if imm9 & 0x100:
                imm9 -= 0x200
            return imm9
        if (insn & 0xFFC003E0) == 0x3DC00000:  # LDR Qt, [X0, #pimm*16]
            return ((insn >> 10) & 0xFFF) * 16
    for insn in insns:
        if (insn & 0xFFC003E0) == 0xF9400000:  # LDR Xt, [X0, #pimm*8]
            return ((insn >> 10) & 0xFFF) * 8
    raise RuntimeError("could not decode svc offset from vtable getter")

def run(debugger, command, result, internal_dict):
    target = debugger.GetSelectedTarget()
    process = target.GetProcess()
    mod = None
    for m in target.module_iter():
        if m.GetFileSpec().GetFilename() == "wechat.dylib":
            mod = m
            break
    if mod is None:
        print("CHATLOG_KEY_ERR:wechat.dylib not loaded")
        return
    base = mod.GetObjectFileHeaderAddress().GetLoadAddress(target)
    mask = read_bytes(process, base + OFFSETS["xor_mask_vm"], 32)
    mgr = read_u64(process, base + OFFSETS["mgr_global_vm"])
    if not mgr:
        print("CHATLOG_KEY_ERR:mgr singleton is NULL")
        return
    vtable = read_u64(process, mgr)
    fn_get_svc = read_u64(process, vtable + OFFSETS["vtable_slot_off"])
    fn_insns = struct.unpack("<8I", read_bytes(process, fn_get_svc, 32))
    svc_off = decode_svc_offset(fn_insns)
    svc = read_u64(process, mgr + svc_off)
    if not svc:
        print("CHATLOG_KEY_ERR:svc pointer is NULL")
        return
    obf = read_libcpp_string(process, svc + OFFSETS["svc_key_str_off"])
    plain = bytes(obf[i] ^ mask[i & 31] for i in range(len(obf)))
    print("CHATLOG_KEY_OK:" + plain.decode("ascii"))

def __lldb_init_module(debugger, internal_dict):
    debugger.HandleCommand("command script add -f lldb_v2_key.run extract_v2_key")
`, string(offsetsJSON))

	scriptPath := filepath.Join(tmpDir, "lldb_v2_key.py")
	if err := os.WriteFile(scriptPath, []byte(pyScript), 0o600); err != nil {
		return "", 0, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		"/usr/bin/lldb",
		"-b",
		"-p", strconv.Itoa(pid),
		"-o", fmt.Sprintf("command script import %s", scriptPath),
		"-o", "extract_v2_key",
		"-o", "detach",
		"-o", "quit",
	)
	out, _ := cmd.CombinedOutput()
	var aesKeyFull string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "CHATLOG_KEY_OK:") {
			candidate := strings.TrimSpace(strings.TrimPrefix(line, "CHATLOG_KEY_OK:"))
			if !hex32Re.MatchString(candidate) {
				return "", 0, fmt.Errorf("unexpected extracted V2 key format: %q", candidate)
			}
			aesKeyFull = candidate
			break
		}
		if strings.HasPrefix(line, "CHATLOG_KEY_ERR:") {
			return "", 0, fmt.Errorf("lldb extraction error: %s", strings.TrimPrefix(line, "CHATLOG_KEY_ERR:"))
		}
	}
	if aesKeyFull == "" {
		tail := string(out)
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		return "", 0, fmt.Errorf("lldb did not return V2 key: %s", tail)
	}

	_, xorKey := GetV4V2Keys()
	if strings.TrimSpace(dataDir) != "" {
		if scannedXor, serr := ScanAndSetXorKey(dataDir); serr == nil {
			xorKey = scannedXor
		}
		if err := verifyV2KeysAgainstDisk(dataDir, []byte(aesKeyFull[:16]), xorKey); err != nil {
			return "", 0, err
		}
	}
	return aesKeyFull, xorKey, nil
}

func verifyV2KeysAgainstDisk(dataDir string, aesKey []byte, xorKey byte) error {
	attachDir := filepath.Join(dataDir, "msg", "attach")
	var verified bool
	var lastErr error
	checked := 0
	_ = filepath.Walk(attachDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), "_t.dat") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) < 32 || !bytes.Equal(data[:6], V4DatHeader2) {
			return nil
		}
		checked++
		if _, _, derr := decryptV4WithKeys(data, aesKey, xorKey); derr == nil {
			verified = true
			return filepath.SkipAll
		} else {
			lastErr = derr
		}
		if checked >= 10 {
			return filepath.SkipAll
		}
		return nil
	})
	if checked == 0 || verified {
		return nil
	}
	return fmt.Errorf("extracted V2 key failed verification against local _t.dat: %v", lastErr)
}
