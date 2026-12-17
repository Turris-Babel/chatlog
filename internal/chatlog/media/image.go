package media

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/sjzar/chatlog/internal/chatlog/ctx"
	"github.com/sjzar/chatlog/internal/chatlog/database"
	"github.com/sjzar/chatlog/pkg/util/dat2img"
)

var (
	keyFromURLRe = regexp.MustCompile(`(?:https?://[^/\s)]*)?/image/([A-Za-z0-9_.-]+)`)
	safeKeyRe    = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
)

// ResolvedImage describes a decrypted and cached WeChat image on local disk.
type ResolvedImage struct {
	Key         string `json:"key"`
	Path        string `json:"path"`
	MimeType    string `json:"mime_type"`
	Ext         string `json:"ext"`
	SourcePath  string `json:"source_path"`
	IsThumbnail bool   `json:"is_thumbnail"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
	Cached      bool   `json:"cached"`
}

type imageCacheMeta struct {
	Key           string `json:"key"`
	Path          string `json:"path"`
	MimeType      string `json:"mime_type"`
	Ext           string `json:"ext"`
	SourcePath    string `json:"source_path"`
	SourceSize    int64  `json:"source_size"`
	SourceMtimeNs int64  `json:"source_mtime_ns"`
	IsThumbnail   bool   `json:"is_thumbnail"`
	Width         int    `json:"width,omitempty"`
	Height        int    `json:"height,omitempty"`
}

// NormalizeImageKey extracts a clean image key stem from a raw MD5, filename, or /image/ URL.
func NormalizeImageKey(raw string) string {
	value := strings.TrimSpace(raw)
	if m := keyFromURLRe.FindStringSubmatch(value); len(m) == 2 {
		value = m[1]
	}
	if idx := strings.IndexAny(value, "?#"); idx >= 0 {
		value = value[:idx]
	}
	value = strings.Trim(value, "/")
	lower := strings.ToLower(value)
	for _, suffix := range []string{"_t.dat", "_h.dat", "_c.dat", ".dat", ".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp"} {
		if strings.HasSuffix(lower, suffix) {
			value = value[:len(value)-len(suffix)]
			break
		}
	}
	return value
}

func siblingVariants(dir, fileName, key string) []string {
	stem := NormalizeImageKey(fileName)
	stems := []string{stem}
	if key != "" && key != stem {
		stems = append(stems, key)
	}
	var out []string
	if fileName != "" {
		out = append(out, filepath.Join(dir, fileName))
	}
	for _, s := range stems {
		if s == "" {
			continue
		}
		out = append(out,
			filepath.Join(dir, s+"_h.dat"),
			filepath.Join(dir, s+".dat"),
			filepath.Join(dir, s+"_c.dat"),
			filepath.Join(dir, s+"_t.dat"),
		)
	}
	return out
}

func pickBestCandidate(paths []string, preferThumbnail bool) (string, bool, bool) {
	type cand struct {
		path    string
		rank    int
		size    int64
		isThumb bool
	}
	seen := make(map[string]struct{}, len(paths))
	var list []cand
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		lower := strings.ToLower(filepath.Base(p))
		isThumb := strings.HasSuffix(lower, "_t.dat")
		isHD := strings.HasSuffix(lower, "_h.dat")
		isC := strings.HasSuffix(lower, "_c.dat")
		var rank int
		if preferThumbnail {
			switch {
			case isThumb:
				rank = 0
			case !isHD:
				rank = 1
			default:
				rank = 2
			}
		} else {
			switch {
			case isHD:
				rank = 0
			case !isThumb && !isC:
				rank = 1
			case isC:
				rank = 2
			default:
				rank = 3
			}
		}
		list = append(list, cand{path: p, rank: rank, size: info.Size(), isThumb: isThumb})
	}
	if len(list) == 0 {
		return "", false, false
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].rank != list[j].rank {
			return list[i].rank < list[j].rank
		}
		return list[i].size > list[j].size
	})
	return list[0].path, list[0].isThumb, true
}

func isWithinDir(baseDir, target string) bool {
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// FindImageDat resolves an image key to its best existing local WeChat .dat file.
func FindImageDat(c *ctx.Context, db *database.Service, keyOrURL string, preferThumbnail bool) (string, string, bool, error) {
	key := NormalizeImageKey(keyOrURL)
	if key == "" {
		return "", "", false, fmt.Errorf("empty image key")
	}
	dataDir := strings.TrimSpace(c.DataDir)
	if dataDir == "" {
		return key, "", false, fmt.Errorf("data_dir is not configured")
	}

	var candidates []string
	if db != nil {
		if m, err := db.GetMedia("image", key); err == nil && m != nil && m.Path != "" {
			absPath := filepath.Join(dataDir, m.Path)
			if isWithinDir(dataDir, absPath) {
				candidates = append(candidates, siblingVariants(filepath.Dir(absPath), filepath.Base(absPath), key)...)
			}
		}
	}
	if best, isThumb, ok := pickBestCandidate(candidates, preferThumbnail); ok {
		return key, best, isThumb, nil
	}

	// Fallback: scan <DataDir>/msg/attach/<chat_hash>/<YYYY-MM>/Img/ newest months first.
	attachRoot := filepath.Join(dataDir, "msg", "attach")
	chatEntries, err := os.ReadDir(attachRoot)
	if err == nil {
		type monthImgDir struct {
			month string
			dir   string
		}
		var imgDirs []monthImgDir
		for _, ce := range chatEntries {
			if !ce.IsDir() {
				continue
			}
			chatPath := filepath.Join(attachRoot, ce.Name())
			monthEntries, err := os.ReadDir(chatPath)
			if err != nil {
				continue
			}
			for _, me := range monthEntries {
				if !me.IsDir() {
					continue
				}
				imgDir := filepath.Join(chatPath, me.Name(), "Img")
				if info, err := os.Stat(imgDir); err == nil && info.IsDir() {
					imgDirs = append(imgDirs, monthImgDir{month: me.Name(), dir: imgDir})
				}
			}
		}
		sort.Slice(imgDirs, func(i, j int) bool {
			return imgDirs[i].month > imgDirs[j].month
		})
		for _, item := range imgDirs {
			cands := siblingVariants(item.dir, key+".dat", key)
			if best, isThumb, ok := pickBestCandidate(cands, preferThumbnail); ok && isWithinDir(dataDir, best) {
				return key, best, isThumb, nil
			}
		}
	}

	return key, "", false, fmt.Errorf("image %q not found in local WeChat storage (may not be downloaded yet)", key)
}

// ConfigureDat2ImgKeys initializes dat2img's V4 V2 AES/XOR keys from Context (chatlog.json)
// and registers the lldb key refresher so expired/missing V2 keys self-heal automatically.
func ConfigureDat2ImgKeys(c *ctx.Context) {
	if c == nil {
		return
	}
	aesKey := strings.TrimSpace(c.ImgAESKey)
	if aesKey == "" && len(strings.TrimSpace(c.ImgAESKeyFull)) >= 16 {
		aesKey = strings.TrimSpace(c.ImgAESKeyFull)[:16]
	}
	var xorByte byte
	hasXor := false
	if rawXor := strings.TrimSpace(c.ImgXorKey); rawXor != "" {
		if v, err := strconv.ParseUint(rawXor, 0, 8); err == nil {
			xorByte = byte(v)
			hasXor = true
		}
	}
	if aesKey != "" || hasXor {
		dat2img.SetV4V2Keys(aesKey, xorByte, hasXor)
	}

	dat2img.SetV2KeyRefresher(func() (string, byte, error) {
		return RefreshV2ImageKeys(c, 0)
	})
}

// RefreshV2ImageKeys attaches lldb read-only to running WeChat, extracts & verifies V2 keys,
// updates dat2img runtime state, and persists them into ~/.chatlog/chatlog.json.
func RefreshV2ImageKeys(c *ctx.Context, pid int) (string, byte, error) {
	dataDir := ""
	if c != nil {
		dataDir = c.DataDir
	}
	aesFull, xorKey, err := dat2img.ExtractWeChatV4V2ImageKeys(dataDir, pid)
	if err != nil {
		return "", 0, err
	}
	dat2img.SetV4V2Keys(aesFull, xorKey, true)
	if c != nil && c.Account != "" {
		c.SetImageKeys(aesFull, xorKey)
	}
	return aesFull, xorKey, nil
}

// ResolveImage locates, decrypts (V1/V2 + WXGF->PNG), and caches a WeChat image under <WorkDir>/images/.
func ResolveImage(c *ctx.Context, db *database.Service, keyOrURL string, preferThumbnail bool) (*ResolvedImage, error) {
	key, datPath, isThumb, err := FindImageDat(c, db, keyOrURL, preferThumbnail)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(datPath)
	if err != nil {
		return nil, err
	}

	workDir := strings.TrimSpace(c.WorkDir)
	if workDir == "" {
		workDir = os.TempDir()
	}
	cacheDir := filepath.Join(workDir, "images")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, fmt.Errorf("create image cache dir: %w", err)
	}

	safeKey := safeKeyRe.ReplaceAllString(key, "_")
	suffix := ""
	if isThumb {
		suffix = "_t"
	}
	metaPath := filepath.Join(cacheDir, safeKey+suffix+".meta.json")

	// Check cache hit
	if rawMeta, err := os.ReadFile(metaPath); err == nil {
		var meta imageCacheMeta
		if json.Unmarshal(rawMeta, &meta) == nil &&
			meta.SourcePath == datPath &&
			meta.SourceSize == info.Size() &&
			meta.SourceMtimeNs == info.ModTime().UnixNano() {
			if cinfo, serr := os.Stat(meta.Path); serr == nil && !cinfo.IsDir() && cinfo.Size() > 0 {
				return &ResolvedImage{
					Key:         key,
					Path:        meta.Path,
					MimeType:    meta.MimeType,
					Ext:         meta.Ext,
					SourcePath:  datPath,
					IsThumbnail: meta.IsThumbnail,
					Width:       meta.Width,
					Height:      meta.Height,
					SizeBytes:   cinfo.Size(),
					Cached:      true,
				}, nil
			}
		}
	}

	rawDat, err := os.ReadFile(datPath)
	if err != nil {
		return nil, err
	}
	imgBytes, ext, err := dat2img.Dat2Image(rawDat)
	if err != nil {
		return nil, err
	}
	mimeType := dat2img.ExtToMime(ext)
	w, h := dat2img.ParseDimensions(imgBytes)

	outPath := filepath.Join(cacheDir, fmt.Sprintf("%s%s.%s", safeKey, suffix, ext))
	if err := atomicWriteFile(outPath, imgBytes, 0o600); err != nil {
		return nil, err
	}

	metaBytes, err := json.Marshal(imageCacheMeta{
		Key:           key,
		Path:          outPath,
		MimeType:      mimeType,
		Ext:           ext,
		SourcePath:    datPath,
		SourceSize:    info.Size(),
		SourceMtimeNs: info.ModTime().UnixNano(),
		IsThumbnail:   isThumb,
		Width:         w,
		Height:        h,
	})
	if err == nil {
		_ = atomicWriteFile(metaPath, metaBytes, 0o600)
	}

	return &ResolvedImage{
		Key:         key,
		Path:        outPath,
		MimeType:    mimeType,
		Ext:         ext,
		SourcePath:  datPath,
		IsThumbnail: isThumb,
		Width:       w,
		Height:      h,
		SizeBytes:   int64(len(imgBytes)),
		Cached:      false,
	}, nil
}

func atomicWriteFile(dest string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(dest), ".chatlog-img-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}
