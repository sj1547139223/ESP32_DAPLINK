package flashalgo

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PackCatalogEntry describes a downloadable CMSIS-Pack (.pack) package for an MCU series.
type PackCatalogEntry struct {
	ID          string   `json:"id"`
	Vendor      string   `json:"vendor"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Series      string   `json:"series"`
	Description string   `json:"description"`
	PackURL     string   `json:"packUrl"`
	Keywords    []string `json:"keywords,omitempty"`
	Curated     bool     `json:"curated"`
}

// CachedAlgo represents an ARM .FLM flash algorithm downloaded or imported into the local library.
type CachedAlgo struct {
	ID           string          `json:"id"`
	FileName     string          `json:"fileName"`
	LocalPath    string          `json:"localPath"`
	Vendor       string          `json:"vendor"`
	PackName     string          `json:"packName"`
	PackVersion  string          `json:"packVersion,omitempty"`
	Source       string          `json:"source"` // "pack-online" | "keil-local" | "imported"
	DeviceName   string          `json:"deviceName"`
	FlashBase    uint32          `json:"flashBase"`
	FlashSize    uint32          `json:"flashSize"`
	PageSize     uint32          `json:"pageSize"`
	RAMStart     uint32          `json:"ramStart"`
	RAMSize      uint32          `json:"ramSize"`
	IsOptionByte bool            `json:"isOptionByte"`
	Default      bool            `json:"default"`
	SHA256       string          `json:"sha256"`
	DownloadedAt string          `json:"downloadedAt"`
	Device       FlashDeviceInfo `json:"device"`
}

// AlgoStore manages the local .FLM flash algorithm cache and online CMSIS-Pack fetching.
type AlgoStore struct {
	mu           sync.Mutex
	dir          string
	indexPath    string
	pidxPath     string
	algos        []CachedAlgo
	pidxPacks    []PackCatalogEntry
	httpClient   *http.Client
	directClient *http.Client
}

// DefaultAlgoDir returns the unified local algorithm cache directory shared by CLI and GUI.
func DefaultAlgoDir() string {
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		return filepath.Join(local, "DAPLink-USB", "algorithms")
	}
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		return filepath.Join(cfg, "DAPLink-USB", "algorithms")
	}
	return filepath.Join(os.TempDir(), "DAPLink-USB-algorithms")
}

// NewAlgoStore initializes the local flash algorithm repository directory.
func NewAlgoStore(baseDir string) (*AlgoStore, error) {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = DefaultAlgoDir()
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, err
	}
	makeTransport := func(proxyFn func(*http.Request) (*url.URL, error)) *http.Transport {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = proxyFn
		tr.DialContext = (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
		tr.TLSHandshakeTimeout = 12 * time.Second
		tr.ResponseHeaderTimeout = 25 * time.Second
		tr.IdleConnTimeout = 60 * time.Second
		tr.MaxIdleConns = 16
		tr.MaxIdleConnsPerHost = 8
		tr.ForceAttemptHTTP2 = true
		return tr
	}
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return validateDownloadURL(req.URL.String())
	}
	s := &AlgoStore{
		dir:       baseDir,
		indexPath: filepath.Join(baseDir, "catalog.json"),
		pidxPath:  filepath.Join(baseDir, "pidx-cache.json"),
		httpClient: &http.Client{
			Transport:     makeTransport(resolveSystemProxy),
			CheckRedirect: checkRedirect,
		},
		directClient: &http.Client{
			Transport:     makeTransport(nil),
			CheckRedirect: checkRedirect,
		},
	}
	s.loadLocked()
	return s, nil
}

func (s *AlgoStore) Dir() string { return s.dir }

func (s *AlgoStore) loadLocked() {
	if raw, err := os.ReadFile(s.indexPath); err == nil {
		var list []CachedAlgo
		if json.Unmarshal(raw, &list) == nil {
			valid := make([]CachedAlgo, 0, len(list))
			for _, a := range list {
				if a.LocalPath != "" {
					if st, err := os.Stat(a.LocalPath); err == nil && !st.IsDir() {
						valid = append(valid, a)
					}
				}
			}
			s.algos = valid
		}
	}
	if raw, err := os.ReadFile(s.pidxPath); err == nil {
		var packs []PackCatalogEntry
		if json.Unmarshal(raw, &packs) == nil {
			s.pidxPacks = packs
		}
	}
}

func (s *AlgoStore) saveLocked() error {
	data, err := json.MarshalIndent(s.algos, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.indexPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.indexPath)
}

// List returns all locally cached .FLM algorithms.
func (s *AlgoStore) List() []CachedAlgo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CachedAlgo, len(s.algos))
	copy(out, s.algos)
	return out
}

// Get finds a cached algorithm by ID, FileName, or DeviceName.
func (s *AlgoStore) Get(selector string) (CachedAlgo, bool) {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return CachedAlgo{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.algos {
		if strings.EqualFold(a.ID, sel) ||
			strings.EqualFold(a.FileName, sel) ||
			strings.EqualFold(a.LocalPath, sel) ||
			strings.EqualFold(a.DeviceName, sel) {
			return a, true
		}
	}
	for _, a := range s.algos {
		if strings.Contains(strings.ToLower(a.FileName), strings.ToLower(sel)) ||
			strings.Contains(strings.ToLower(a.DeviceName), strings.ToLower(sel)) {
			return a, true
		}
	}
	return CachedAlgo{}, false
}

// Delete removes a cached algorithm from disk and catalog.
func (s *AlgoStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i, a := range s.algos {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("未找到算法 %q", id)
	}
	p := s.algos[idx].LocalPath
	s.algos = append(s.algos[:idx], s.algos[idx+1:]...)
	if rel, err := filepath.Rel(s.dir, p); err == nil && !strings.HasPrefix(rel, "..") {
		_ = os.Remove(p)
	}
	return s.saveLocked()
}

// MatchBest recommends the highest-scoring non-Option-Byte cached FLM for a target chip & firmware image.
// When keywords are provided, at least one keyword MUST match so unrelated chips sharing 0x08000000 never collide.
func (s *AlgoStore) MatchBest(keywords []string, flashBase uint32, flashNeeded uint32) *CachedAlgo {
	algos := s.List()
	var best *CachedAlgo
	bestScore := -1

	var cleanKWs []string
	wantSpecialty := false
	for _, kw := range keywords {
		k := strings.ToLower(strings.TrimSpace(kw))
		if k == "" {
			continue
		}
		cleanKWs = append(cleanKWs, k)
		if strings.Contains(k, "qspi") || strings.Contains(k, "ospi") || strings.Contains(k, "ext") ||
			strings.Contains(k, "otp") || strings.Contains(k, "nand") || strings.Contains(k, "nor") ||
			strings.Contains(k, "spi") || strings.Contains(k, "dual") || strings.Contains(k, "cm4") {
			wantSpecialty = true
		}
	}

	for i := range algos {
		a := &algos[i]
		if a.IsOptionByte {
			continue
		}
		fileLow := strings.ToLower(a.FileName)
		devLow := strings.ToLower(a.DeviceName)
		hay := fileLow + " " + devLow + " " + strings.ToLower(a.PackName)

		// Skip external QSPI/OSPI/NOR/OTP/dual-core specialty algorithms unless explicitly requested.
		if !wantSpecialty {
			if strings.Contains(fileLow, "otp") || strings.Contains(fileLow, "qspi") ||
				strings.Contains(fileLow, "ospi") || strings.Contains(fileLow, "fmc_") ||
				strings.Contains(fileLow, "nor") || strings.Contains(fileLow, "nand") ||
				strings.Contains(fileLow, "spi_") || strings.Contains(fileLow, "_ext") ||
				strings.Contains(fileLow, "_m4") || strings.Contains(fileLow, "_cm4") ||
				strings.Contains(fileLow, "_sec") || strings.Contains(fileLow, "_ns") {
				continue
			}
		}

		score := 0
		matchedKW := false
		for rank, kw := range cleanKWs {
			if strings.Contains(fileLow, kw) {
				matchedKW = true
				bonus := 90 - rank*12
				if bonus < 20 {
					bonus = 20
				}
				score += bonus
			} else if strings.Contains(hay, kw) {
				matchedKW = true
				bonus := 55 - rank*8
				if bonus < 15 {
					bonus = 15
				}
				score += bonus
			}
		}
		if len(cleanKWs) > 0 && !matchedKW {
			continue
		}

		if flashBase != 0 && a.FlashBase == flashBase {
			score += 25
		} else if flashBase != 0 && a.FlashBase != flashBase {
			score -= 30
		}

		if flashNeeded > 0 {
			if a.FlashSize == flashNeeded {
				score += 35
			} else if a.FlashSize >= flashNeeded {
				score += 15
			} else if a.FlashSize > 0 {
				score -= 40
			}
		}

		if a.Default {
			score += 6
		}
		if score > bestScore && score >= 25 {
			bestScore = score
			cp := *a
			best = &cp
		}
	}
	return best
}

var slugCleanRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func sanitizeSlug(s string) string {
	s = slugCleanRe.ReplaceAllString(strings.TrimSpace(s), "_")
	return strings.Trim(s, "_")
}

type pdscMeta struct {
	ramStart uint32
	ramSize  uint32
	def      bool
}

func (s *AlgoStore) upsertFLM(
	fileName string,
	raw []byte,
	vendor, packName, packVersion, source string,
	meta *pdscMeta,
) (CachedAlgo, error) {
	// Parse and validate ELF/FLM outside s.mu so malformed files or panics can never leak the lock.
	parsed, err := ParseFLMBytes(raw)
	if err != nil {
		return CachedAlgo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commitParsedFLMLocked(fileName, raw, parsed, vendor, packName, packVersion, source, meta)
}

func (s *AlgoStore) upsertFLMLocked(
	fileName string,
	raw []byte,
	vendor, packName, packVersion, source string,
	meta *pdscMeta,
) (CachedAlgo, error) {
	parsed, err := ParseFLMBytes(raw)
	if err != nil {
		return CachedAlgo{}, err
	}
	return s.commitParsedFLMLocked(fileName, raw, parsed, vendor, packName, packVersion, source, meta)
}

func (s *AlgoStore) commitParsedFLMLocked(
	fileName string,
	raw []byte,
	parsed *ParsedFLM,
	vendor, packName, packVersion, source string,
	meta *pdscMeta,
) (CachedAlgo, error) {
	baseName := filepath.Base(strings.ReplaceAll(fileName, "\\", "/"))
	if baseName == "" {
		baseName = "algo.FLM"
	}
	sum := sha256.Sum256(raw)
	shaHex := hex.EncodeToString(sum[:16])

	prefix := sanitizeSlug(packName)
	if prefix == "" {
		prefix = sanitizeSlug(vendor)
	}
	if prefix == "" {
		prefix = "local"
	}
	id := strings.ToLower(prefix + "-" + sanitizeSlug(baseName))

	subDir := filepath.Join(s.dir, prefix)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		return CachedAlgo{}, err
	}
	dstPath := filepath.Join(subDir, baseName)
	if err := os.WriteFile(dstPath, raw, 0o644); err != nil {
		return CachedAlgo{}, err
	}

	ramStart := uint32(0x20000000)
	ramSize := uint32(16 * 1024)
	isDef := false
	if meta != nil {
		if meta.ramStart != 0 {
			ramStart = meta.ramStart
		}
		if meta.ramSize >= 2048 {
			ramSize = meta.ramSize
		}
		isDef = meta.def
	}
	// Ensure RAMSize fits CodeSize + 1KB stack + at least 1 page buffer
	minNeed := parsed.CodeSize + parsed.StackSize + parsed.Device.PageSize + 64
	if ramSize < minNeed {
		ramSize = (minNeed + 4095) & ^uint32(4095)
	}

	entry := CachedAlgo{
		ID:           id,
		FileName:     baseName,
		LocalPath:    dstPath,
		Vendor:       vendor,
		PackName:     packName,
		PackVersion:  packVersion,
		Source:       source,
		DeviceName:   parsed.Device.Name,
		FlashBase:    parsed.Device.DevAddr,
		FlashSize:    parsed.Device.DevSize,
		PageSize:     parsed.Device.PageSize,
		RAMStart:     ramStart,
		RAMSize:      ramSize,
		IsOptionByte: parsed.Device.IsOptionByteAlgo(baseName),
		Default:      isDef,
		SHA256:       shaHex,
		DownloadedAt: time.Now().Format(time.RFC3339),
		Device:       parsed.Device,
	}

	replaced := false
	for i := range s.algos {
		if s.algos[i].ID == entry.ID {
			s.algos[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		s.algos = append(s.algos, entry)
	}
	sort.SliceStable(s.algos, func(i, j int) bool {
		if s.algos[i].IsOptionByte != s.algos[j].IsOptionByte {
			return !s.algos[i].IsOptionByte
		}
		return strings.ToLower(s.algos[i].FileName) < strings.ToLower(s.algos[j].FileName)
	})
	return entry, nil
}

// ImportBytes imports a local .FLM file or .pack archive bytes into the local algorithm store.
func (s *AlgoStore) ImportBytes(fileName string, raw []byte, vendorHint string) ([]CachedAlgo, error) {
	low := strings.ToLower(fileName)
	if strings.HasSuffix(low, ".pack") || strings.HasSuffix(low, ".zip") ||
		(len(raw) >= 4 && raw[0] == 'P' && raw[1] == 'K' && raw[2] == 0x03 && raw[3] == 0x04) {
		return s.extractFromPackZipReader(bytes.NewReader(raw), int64(len(raw)), filepath.Base(fileName), vendorHint, "imported")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if vendorHint == "" {
		vendorHint = "Local"
	}
	entry, err := s.upsertFLMLocked(fileName, raw, vendorHint, "Imported", "", "imported", nil)
	if err != nil {
		return nil, err
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return []CachedAlgo{entry}, nil
}

const keilBlobPackBase = "https://sadevicepacksdqaus.blob.core.windows.net/pack/"

func normalizeKeilPackURL(u string) string {
	u = strings.TrimSpace(u)
	low := strings.ToLower(u)
	for _, prefix := range []string{
		"https://www.keil.com/pack/",
		"http://www.keil.com/pack/",
		"https://keilpack.azureedge.net/pack/",
		"http://keilpack.azureedge.net/pack/",
	} {
		if strings.HasPrefix(low, prefix) {
			return keilBlobPackBase + u[len(prefix):]
		}
	}
	if strings.HasPrefix(low, "http://developer.nordicsemi.com/") ||
		strings.HasPrefix(low, "http://www.mindmotion.com.cn/download/mdk_keil/") {
		return "https://" + u[len("http://"):]
	}
	return u
}

// validateDownloadURL enforces HTTPS for executable .FLM/.pack downloads (only permitting http:// on loopback for local tests).
func validateDownloadURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("下载链接格式无效: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
		return fmt.Errorf("安全策略拒绝明文 HTTP 下载可执行烧录算法 (%s)，请改用 HTTPS 链接或本地导入 .FLM/.pack", rawURL)
	}
	return fmt.Errorf("不支持的下载协议 %q（仅允许 HTTPS）", u.Scheme)
}

// CuratedPackCatalog returns built-in verified CMSIS-Pack entries for popular international & Chinese MCUs.
func CuratedPackCatalog() []PackCatalogEntry {
	return []PackCatalogEntry{
		{ID: "Keil.STM32F0xx_DFP", Vendor: "STMicroelectronics", Name: "STM32F0xx_DFP", Version: "2.1.1", Series: "STM32F0", Description: "STM32F030 / F031 / F042 / F051 / F070 / F072 / F091 全系列烧录与选项字节算法", PackURL: keilBlobPackBase + "Keil.STM32F0xx_DFP.2.1.1.pack", Keywords: []string{"stm32f0", "f030", "f051", "f072"}, Curated: true},
		{ID: "Keil.STM32F1xx_DFP", Vendor: "STMicroelectronics", Name: "STM32F1xx_DFP", Version: "2.4.1", Series: "STM32F1", Description: "STM32F103C8/RB/VE/ZE / F105 / F107 全容量 Flash 与 STM32F10x_OPT 选项字节算法", PackURL: keilBlobPackBase + "Keil.STM32F1xx_DFP.2.4.1.pack", Keywords: []string{"stm32f1", "f103", "c8t6", "rct6", "zet6"}, Curated: true},
		{ID: "Keil.STM32F2xx_DFP", Vendor: "STMicroelectronics", Name: "STM32F2xx_DFP", Version: "2.11.0", Series: "STM32F2", Description: "STM32F205 / F207 / F215 / F217 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32F2xx_DFP.2.11.0.pack", Keywords: []string{"stm32f2", "f205", "f207"}, Curated: true},
		{ID: "Keil.STM32F3xx_DFP", Vendor: "STMicroelectronics", Name: "STM32F3xx_DFP", Version: "2.2.2", Series: "STM32F3", Description: "STM32F302 / F303 / F334 / F373 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32F3xx_DFP.2.2.2.pack", Keywords: []string{"stm32f3", "f303", "f334"}, Curated: true},
		{ID: "Keil.STM32F4xx_DFP", Vendor: "STMicroelectronics", Name: "STM32F4xx_DFP", Version: "2.17.1", Series: "STM32F4", Description: "STM32F401 / F405 / F407 / F411 / F429 / F446 全系列 Flash 与 OTP/OPT 算法", PackURL: keilBlobPackBase + "Keil.STM32F4xx_DFP.2.17.1.pack", Keywords: []string{"stm32f4", "f401", "f405", "f407", "f411", "f429"}, Curated: true},
		{ID: "Keil.STM32F7xx_DFP", Vendor: "STMicroelectronics", Name: "STM32F7xx_DFP", Version: "2.16.0", Series: "STM32F7", Description: "STM32F746 / F750 / F767 / F777 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32F7xx_DFP.2.16.0.pack", Keywords: []string{"stm32f7", "f746", "f750", "f767"}, Curated: true},
		{ID: "Keil.STM32C0xx_DFP", Vendor: "STMicroelectronics", Name: "STM32C0xx_DFP", Version: "2.4.0", Series: "STM32C0", Description: "STM32C011 / C031 / C051 / C071 / C091 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32C0xx_DFP.2.4.0.pack", Keywords: []string{"stm32c0", "c011", "c031", "c071"}, Curated: true},
		{ID: "Keil.STM32G0xx_DFP", Vendor: "STMicroelectronics", Name: "STM32G0xx_DFP", Version: "1.5.0", Series: "STM32G0", Description: "STM32G030 / G031 / G070 / G071 / G0B1 全系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32G0xx_DFP.1.5.0.pack", Keywords: []string{"stm32g0", "g030", "g031", "g070", "g071", "g0b1"}, Curated: true},
		{ID: "Keil.STM32G4xx_DFP", Vendor: "STMicroelectronics", Name: "STM32G4xx_DFP", Version: "1.6.0", Series: "STM32G4", Description: "STM32G431 / G473 / G474 / G491 全系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32G4xx_DFP.1.6.0.pack", Keywords: []string{"stm32g4", "g431", "g474", "g491"}, Curated: true},
		{ID: "Keil.STM32H7xx_DFP", Vendor: "STMicroelectronics", Name: "STM32H7xx_DFP", Version: "3.1.1", Series: "STM32H7", Description: "STM32H743 / H750 / H723 / H7A3 / H7B0 内置 Flash 烧录算法", PackURL: keilBlobPackBase + "Keil.STM32H7xx_DFP.3.1.1.pack", Keywords: []string{"stm32h7", "h743", "h750", "h723"}, Curated: true},
		{ID: "Keil.STM32L0xx_DFP", Vendor: "STMicroelectronics", Name: "STM32L0xx_DFP", Version: "2.3.0", Series: "STM32L0", Description: "STM32L011 / L031 / L051 / L071 / L072 低功耗系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32L0xx_DFP.2.3.0.pack", Keywords: []string{"stm32l0", "l051", "l071"}, Curated: true},
		{ID: "Keil.STM32L4xx_DFP", Vendor: "STMicroelectronics", Name: "STM32L4xx_DFP", Version: "2.7.0", Series: "STM32L4", Description: "STM32L431 / L432 / L476 / L496 / L4R5 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32L4xx_DFP.2.7.0.pack", Keywords: []string{"stm32l4", "l431", "l476"}, Curated: true},
		{ID: "Keil.STM32L5xx_DFP", Vendor: "STMicroelectronics", Name: "STM32L5xx_DFP", Version: "2.1.0", Series: "STM32L5", Description: "STM32L552 / L562 Cortex-M33 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32L5xx_DFP.2.1.0.pack", Keywords: []string{"stm32l5", "l552", "l562"}, Curated: true},
		{ID: "Keil.STM32U5xx_DFP", Vendor: "STMicroelectronics", Name: "STM32U5xx_DFP", Version: "2.2.0", Series: "STM32U5", Description: "STM32U575 / U585 / U5A5 Cortex-M33 系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32U5xx_DFP.2.2.0.pack", Keywords: []string{"stm32u5", "u575", "u585"}, Curated: true},
		{ID: "Keil.STM32WBxx_DFP", Vendor: "STMicroelectronics", Name: "STM32WBxx_DFP", Version: "2.0.1", Series: "STM32WB", Description: "STM32WB55 / WB35 / WB15 蓝牙双核系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32WBxx_DFP.2.0.1.pack", Keywords: []string{"stm32wb", "wb55", "wb35"}, Curated: true},
		{ID: "Keil.STM32WLxx_DFP", Vendor: "STMicroelectronics", Name: "STM32WLxx_DFP", Version: "2.1.0", Series: "STM32WL", Description: "STM32WLE5 / WL55 Sub-GHz 无线系列烧录算法", PackURL: keilBlobPackBase + "Keil.STM32WLxx_DFP.2.1.0.pack", Keywords: []string{"stm32wl", "wle5", "wl55"}, Curated: true},
		{ID: "GigaDevice.GD32F10x_DFP", Vendor: "GigaDevice", Name: "GD32F10x_DFP", Version: "2.0.3", Series: "GD32F10x", Description: "兆易创新 GD32F103 / F105 / F107 烧录与 OB 选项字节算法", PackURL: "https://gd32mcu.com/data/documents/pack/GigaDevice.GD32F10x_DFP.2.0.3.pack", Keywords: []string{"gd32", "gd32f1", "gd32f103"}, Curated: true},
		{ID: "GigaDevice.GD32F30x_DFP", Vendor: "GigaDevice", Name: "GD32F30x_DFP", Version: "2.2.1", Series: "GD32F30x", Description: "兆易创新 GD32F303 / F305 / F307 高速 M4 烧录算法", PackURL: "https://gd32mcu.com/data/documents/pack/GigaDevice.GD32F30x_DFP.2.2.1.pack", Keywords: []string{"gd32", "gd32f3", "gd32f303"}, Curated: true},
		{ID: "Geehy.APM32F1xx_DFP", Vendor: "Geehy", Name: "APM32F1xx_DFP", Version: "1.2.2", Series: "APM32F1", Description: "极海 APM32F103 系列 Flash 与 OB 烧录算法", PackURL: "https://global.geehy.com/uploads/tool/Geehy.APM32F1xx_DFP.1.2.2.pack", Keywords: []string{"apm32", "apm32f1", "apm32f103"}, Curated: true},
		{ID: "Puya.PY32F0xx_DFP", Vendor: "Puya", Name: "PY32F0xx_DFP", Version: "1.2.8", Series: "PY32F0", Description: "普冉 PY32F002A / PY32F002B / PY32F003 / PY32F030 烧录与选项字节算法", PackURL: "https://www.puyasemi.com/uploadfiles/Puya.PY32F0xx_DFP.1.2.8.pack", Keywords: []string{"py32", "py32f0", "py32f002", "py32f030"}, Curated: true},
		{ID: "NSING.N32G45x_DFP", Vendor: "NSING", Name: "N32G45x_DFP", Version: "1.0.7", Series: "N32G45x", Description: "国民技术 N32G455 / N32G457 / N32G452 Cortex-M4 烧录算法", PackURL: "https://www.nsing.com.sg/public/uploads/armpacks/NSING.N32G45x_DFP.1.0.7.pack", Keywords: []string{"n32", "n32g45", "n32g455", "n32g457", "n32g452", "nationstech", "nsing"}, Curated: true},
		{ID: "NSING.N32G43x_DFP", Vendor: "NSING", Name: "N32G43x_DFP", Version: "0.9.7", Series: "N32G43x", Description: "国民技术 N32G435 / N32G432 Cortex-M4 烧录算法", PackURL: "https://www.nsing.com.sg/public/uploads/armpacks/NSING.N32G43x_DFP.0.9.7.pack", Keywords: []string{"n32", "n32g43", "n32g435", "n32g432", "nationstech", "nsing"}, Curated: true},
		{ID: "NSING.N32G430_DFP", Vendor: "NSING", Name: "N32G430_DFP", Version: "1.1.1", Series: "N32G430", Description: "国民技术 N32G430C8 / K8 Cortex-M4 烧录算法", PackURL: "https://www.nsing.com.sg/public/uploads/armpacks/NSING.N32G430_DFP.1.1.1.pack", Keywords: []string{"n32", "n32g430", "nationstech", "nsing"}, Curated: true},
		{ID: "NSING.N32L40x_DFP", Vendor: "NSING", Name: "N32L40x_DFP", Version: "1.0.2", Series: "N32L40x", Description: "国民技术 N32L406 / N32L403 低功耗 Cortex-M4 烧录算法", PackURL: "https://www.nsing.com.sg/public/uploads/armpacks/NSING.N32L40x_DFP.1.0.2.pack", Keywords: []string{"n32", "n32l40", "n32l406", "n32l403", "nationstech", "nsing"}, Curated: true},
		{ID: "NSING.N32G031_DFP", Vendor: "NSING", Name: "N32G031_DFP", Version: "1.0.5", Series: "N32G031", Description: "国民技术 N32G031 / N32G003 Cortex-M0 烧录算法", PackURL: "https://www.nsing.com.sg/public/uploads/armpacks/NSING.N32G031_DFP.1.0.5.pack", Keywords: []string{"n32", "n32g031", "n32g030", "n32g003", "nationstech", "nsing"}, Curated: true},
		{ID: "HDSC.HC32F460", Vendor: "HDSC", Name: "HC32F460", Version: "1.0.11", Series: "HC32F460", Description: "小华/华大 HC32F460 Cortex-M4 Flash (256K/512K) 与 OTP 烧录算法", PackURL: "https://raw.githubusercontent.com/hdscmcu/pack/master/HDSC.HC32F460.1.0.11.pack", Keywords: []string{"hc32", "hc32f460", "hdsc", "xhsc"}, Curated: true},
		{ID: "HDSC.HC32F4A0", Vendor: "HDSC", Name: "HC32F4A0", Version: "1.0.8", Series: "HC32F4A0", Description: "小华/华大 HC32F4A0 高性能 Cortex-M4 (512K/1M/2M) 烧录算法", PackURL: "https://raw.githubusercontent.com/hdscmcu/pack/master/HDSC.HC32F4A0.1.0.8.pack", Keywords: []string{"hc32", "hc32f4a0", "hdsc", "xhsc"}, Curated: true},
		{ID: "HDSC.HC32L136", Vendor: "HDSC", Name: "HC32L136", Version: "1.0.1", Series: "HC32L136", Description: "小华/华大 HC32L136 / HC32L130 超低功耗 Cortex-M0+ 烧录算法", PackURL: "https://raw.githubusercontent.com/hdscmcu/pack/master/HDSC.HC32L136.1.0.1.pack", Keywords: []string{"hc32", "hc32l136", "hc32l130", "hdsc", "xhsc"}, Curated: true},
		{ID: "HDSC.HC32L19X", Vendor: "HDSC", Name: "HC32L19X", Version: "1.0.1", Series: "HC32L19X", Description: "小华/华大 HC32L196 / HC32L190 (256KB) Cortex-M0+ 烧录算法", PackURL: "https://raw.githubusercontent.com/hdscmcu/pack/master/HDSC.HC32L19X.1.0.1.pack", Keywords: []string{"hc32", "hc32l196", "hc32l190", "hc32l19x", "hdsc", "xhsc"}, Curated: true},
		{ID: "HDSC.HC32F030", Vendor: "HDSC", Name: "HC32F030", Version: "1.0.1", Series: "HC32F030", Description: "小华/华大 HC32F030 (64KB) Cortex-M0+ 烧录算法", PackURL: "https://raw.githubusercontent.com/hdscmcu/pack/master/HDSC.HC32F030.1.0.1.pack", Keywords: []string{"hc32", "hc32f030", "hdsc", "xhsc"}, Curated: true},
		{ID: "HDSC.HC32F005", Vendor: "HDSC", Name: "HC32F005", Version: "1.0.1", Series: "HC32F005", Description: "小华/华大 HC32F005 / HC32F003 (32KB) Cortex-M0+ 烧录算法", PackURL: "https://raw.githubusercontent.com/hdscmcu/pack/master/HDSC.HC32F005.1.0.1.pack", Keywords: []string{"hc32", "hc32f005", "hc32f003", "hdsc", "xhsc"}, Curated: true},
		{ID: "MindMotion.MM32F103x8xB_DFP", Vendor: "MindMotion", Name: "MM32F103x8xB_DFP", Version: "1.4.8", Series: "MM32F103", Description: "灵动微电子 MM32F103C8 / CB (64K/128K) 烧录算法", PackURL: "https://www.mindmotion.com.cn/Download/MDK_KEIL/MindMotion.MM32F103x8xB_DFP.1.4.8.pack", Keywords: []string{"mm32", "mm32f103", "mindmotion"}, Curated: true},
		{ID: "MindMotion.MM32F031_DFP", Vendor: "MindMotion", Name: "MM32F031_DFP", Version: "1.4.3", Series: "MM32F031", Description: "灵动微电子 MM32F031 (16K/32K/64K/128K) 烧录算法", PackURL: "https://www.mindmotion.com.cn/Download/MDK_KEIL/MindMotion.MM32F031_DFP.1.4.3.pack", Keywords: []string{"mm32", "mm32f031", "mindmotion"}, Curated: true},
		{ID: "MindMotion.MM32F3270_DFP", Vendor: "MindMotion", Name: "MM32F3270_DFP", Version: "1.0.5", Series: "MM32F3270", Description: "灵动微电子 MM32F3270 / F3277 (256K/512K) 烧录算法", PackURL: "https://www.mindmotion.com.cn/Download/MDK_KEIL/MindMotion.MM32F3270_DFP.1.0.5.pack", Keywords: []string{"mm32", "mm32f3270", "mm32f3277", "mindmotion"}, Curated: true},
		{ID: "MindMotion.MM32F0140_DFP", Vendor: "MindMotion", Name: "MM32F0140_DFP", Version: "0.0.6", Series: "MM32F0140", Description: "灵动微电子 MM32F0140 / F0144 (32K/64K) 烧录算法", PackURL: "https://www.mindmotion.com.cn/Download/MDK_KEIL/MindMotion.MM32F0140_DFP.0.0.6.pack", Keywords: []string{"mm32", "mm32f0140", "mm32f0144", "mindmotion"}, Curated: true},
		{ID: "MindMotion.MM32SPIN0x_DFP", Vendor: "MindMotion", Name: "MM32SPIN0x_DFP", Version: "1.0.8", Series: "MM32SPIN", Description: "灵动微电子 MM32SPIN05 / SPIN06 / SPIN07 电机系列烧录算法", PackURL: "https://www.mindmotion.com.cn/Download/MDK_KEIL/MindMotion.MM32SPIN0x_DFP.1.0.8.pack", Keywords: []string{"mm32", "mm32spin", "mm32spin05", "mm32spin06", "mindmotion"}, Curated: true},
		{ID: "NordicSemiconductor.nRF_DeviceFamilyPack", Vendor: "NordicSemiconductor", Name: "nRF_DeviceFamilyPack", Version: "8.44.1", Series: "nRF51/nRF52", Description: "Nordic nRF51822 / nRF52810 / nRF52832 / nRF52840 Flash 与 UICR 烧录算法", PackURL: "https://developer.nordicsemi.com/nRF5_SDK/pieces/nRF_DeviceFamilyPack/NordicSemiconductor.nRF_DeviceFamilyPack.8.44.1.pack", Keywords: []string{"nrf52", "nrf51", "nrf52832", "nrf52840"}, Curated: true},
		{ID: "Keil.LPC1700_DFP", Vendor: "NXP", Name: "LPC1700_DFP", Version: "2.7.2", Series: "LPC1700", Description: "NXP LPC175x / LPC1768 / LPC1769 IAP Flash 烧录算法", PackURL: keilBlobPackBase + "Keil.LPC1700_DFP.2.7.2.pack", Keywords: []string{"lpc1768", "lpc1700", "nxp"}, Curated: true},
	}
}

// SearchCatalog searches both the built-in curated catalog and any synced Keil CMSIS-Pack index.pidx entries.
// Supports both family queries ("STM32H7", "GD32") and full MCU part numbers ("STM32H723ZGT6", "STM32F407VET6").
func (s *AlgoStore) SearchCatalog(query string, limit int) []PackCatalogEntry {
	if limit <= 0 {
		limit = 40
	}
	q := strings.ToLower(strings.TrimSpace(query))

	s.mu.Lock()
	pidx := append([]PackCatalogEntry(nil), s.pidxPacks...)
	s.mu.Unlock()

	seen := make(map[string]bool)
	var all []PackCatalogEntry
	for _, c := range CuratedPackCatalog() {
		seen[strings.ToLower(c.ID)] = true
		all = append(all, c)
	}
	for _, p := range pidx {
		key := strings.ToLower(p.ID)
		if !seen[key] {
			seen[key] = true
			all = append(all, p)
		}
	}

	tokens := strings.Fields(q)
	if len(tokens) == 0 {
		if len(all) > limit {
			return all[:limit]
		}
		return all
	}

	// Expand full chip part numbers (e.g. "stm32h723zgt6" -> ["stm32h723zgt6", "stm32h723", "stm32h7"],
	// "mm32spin05pf" -> ["mm32spin05pf", "mm32spin05"]) so users can search by exact part number printed on the chip.
	tokenVariants := make([][]string, len(tokens))
	for i, tok := range tokens {
		vars := []string{tok}
		if pfx, sub, _ := parseChipSubfamilyAndKB(tok); sub != "" {
			if sub != tok {
				vars = append(vars, sub)
			}
			if pfx != "" && len(sub) >= len(pfx)+2 {
				series := sub[:len(pfx)+2] // e.g. "stm32h7", "gd32f1", "cw32l0"
				if series != sub {
					vars = append(vars, series)
				}
			}
		}
		tokenVariants[i] = vars
	}

	type scoredEntry struct {
		entry PackCatalogEntry
		score int
	}
	var scored []scoredEntry
	for _, item := range all {
		idLow := strings.ToLower(item.ID)
		seriesLow := strings.ToLower(item.Series)
		hay := strings.ToLower(item.ID + " " + item.Vendor + " " + item.Name + " " + item.Series + " " + item.Description + " " + strings.Join(item.Keywords, " "))

		totalScore := 0
		matchedAll := true
		for _, vars := range tokenVariants {
			bestTokScore := 0
			for idx, v := range vars {
				if strings.Contains(hay, v) {
					sc := 40 - idx*10
					if idLow == v || seriesLow == v {
						sc += 40
					} else if strings.Contains(idLow, v) || strings.Contains(seriesLow, v) {
						sc += 20
					}
					if sc > bestTokScore {
						bestTokScore = sc
					}
				}
			}
			if bestTokScore == 0 {
				matchedAll = false
				break
			}
			totalScore += bestTokScore
		}
		if !matchedAll {
			continue
		}
		if item.Curated {
			totalScore += 30
		}
		if strings.Contains(idLow, "_dfp") {
			totalScore += 15
		}
		scored = append(scored, scoredEntry{entry: item, score: totalScore})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].score > scored[j].score
	})
	out := make([]PackCatalogEntry, 0, min(len(scored), limit))
	for i := 0; i < len(scored) && i < limit; i++ {
		out = append(out, scored[i].entry)
	}
	return out
}

// RefreshPidxIndex fetches the official Arm Keil CMSIS-Pack Master Index (index.pidx) so 1000+ chip vendor DFPs can be searched and pulled.
func (s *AlgoStore) RefreshPidxIndex(ctx context.Context) (int, error) {
	urls := []string{
		"https://sadevicepacksdqaus.blob.core.windows.net/idxfile/index.pidx",
		"https://www.keil.com/pack/index.pidx",
	}
	var body []byte
	var lastErr error
	for _, u := range urls {
		resp, err := s.doHTTPWithRetry(ctx, 25*time.Second, func(reqCtx context.Context) (*http.Request, error) {
			req, rerr := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
			if rerr != nil {
				return nil, rerr
			}
			req.Header.Set("User-Agent", "DAPLink-USB-FlashTool/1.0")
			return req, nil
		})
		if err != nil {
			lastErr = err
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && rerr == nil && len(data) > 64 {
			body = data
			break
		}
		lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if len(body) == 0 {
		return 0, fmt.Errorf("获取官方 CMSIS-Pack 索引失败: %v", lastErr)
	}

	type pdscTag struct {
		URL        string `xml:"url,attr"`
		Vendor     string `xml:"vendor,attr"`
		Name       string `xml:"name,attr"`
		Version    string `xml:"version,attr"`
		Deprecated string `xml:"deprecated,attr"`
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	var entries []PackCatalogEntry
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "pdsc" {
			continue
		}
		var t pdscTag
		if err := dec.DecodeElement(&t, &se); err != nil {
			continue
		}
		if t.Deprecated != "" || t.Vendor == "" || t.Name == "" || t.Version == "" || t.URL == "" {
			continue
		}
		lowName := strings.ToLower(t.Name)
		if strings.HasSuffix(lowName, "_bsp") || strings.Contains(lowName, "-bsp") || strings.Contains(lowName, "_tfm") || strings.Contains(lowName, "middleware") {
			continue
		}
		if !strings.Contains(lowName, "dfp") && !strings.Contains(lowName, "pack") && !strings.Contains(lowName, "stm32") && !strings.Contains(lowName, "nrf") && !strings.Contains(lowName, "gd32") && !strings.Contains(lowName, "hc32") && !strings.Contains(lowName, "n32") && !strings.Contains(lowName, "mm32") && !strings.Contains(lowName, "at32") && !strings.Contains(lowName, "hk32") {
			continue
		}
		baseURL := t.URL
		if !strings.HasSuffix(baseURL, "/") {
			baseURL += "/"
		}
		packURL := normalizeKeilPackURL(fmt.Sprintf("%s%s.%s.%s.pack", baseURL, t.Vendor, t.Name, t.Version))
		entries = append(entries, PackCatalogEntry{
			ID:          t.Vendor + "." + t.Name,
			Vendor:      t.Vendor,
			Name:        t.Name,
			Version:     t.Version,
			Series:      strings.TrimSuffix(t.Name, "_DFP"),
			Description: fmt.Sprintf("%s %s (%s) 官方 CMSIS-Pack 算法包", t.Vendor, t.Name, t.Version),
			PackURL:     packURL,
		})
	}
	if len(entries) == 0 {
		return 0, errors.New("CMSIS-Pack 索引未解析到有效 DFP 条目")
	}

	s.mu.Lock()
	s.pidxPacks = entries
	if b, err := json.Marshal(entries); err == nil {
		_ = os.WriteFile(s.pidxPath, b, 0o644)
	}
	s.mu.Unlock()
	return len(entries), nil
}

// PullOnline downloads .FLM flash algorithms from a PackCatalogEntry ID or direct .pack / .FLM URL.
// Uses HTTP Range ZIP Central-Directory extraction first so 150 MB packs pull in ~1 second!
func (s *AlgoStore) PullOnline(ctx context.Context, packIDOrURL string, filterKeyword string, progress func(string)) ([]CachedAlgo, error) {
	if progress == nil {
		progress = func(string) {}
	}
	target := strings.TrimSpace(packIDOrURL)
	if target == "" {
		return nil, errors.New("请指定芯片包 ID 或 .pack / .FLM 下载链接")
	}

	var entry PackCatalogEntry
	if strings.HasPrefix(strings.ToLower(target), "http://") || strings.HasPrefix(strings.ToLower(target), "https://") {
		norm := normalizeKeilPackURL(target)
		entry = PackCatalogEntry{
			ID:      filepath.Base(norm),
			Vendor:  "Online",
			Name:    strings.TrimSuffix(filepath.Base(norm), filepath.Ext(norm)),
			PackURL: norm,
		}
	} else {
		matches := s.SearchCatalog(target, 10)
		found := false
		for _, m := range matches {
			if strings.EqualFold(m.ID, target) || strings.EqualFold(m.Name, target) || strings.EqualFold(m.Series, target) {
				entry = m
				found = true
				break
			}
		}
		if !found && len(matches) > 0 {
			entry = matches[0]
			found = true
		}
		if !found {
			return nil, fmt.Errorf("未找到匹配的芯片算法包 %q（可先点「同步 Keil 官方全量索引」或直接粘贴 .pack/.FLM 链接）", target)
		}
	}

	entry.PackURL = normalizeKeilPackURL(entry.PackURL)
	if err := validateDownloadURL(entry.PackURL); err != nil {
		return nil, err
	}

	// Direct single .FLM URL
	if strings.HasSuffix(strings.ToLower(entry.PackURL), ".flm") {
		progress("正在下载单文件算法 " + entry.PackURL + " ...")
		raw, err := s.fetchFullBytes(ctx, entry.PackURL, 8<<20)
		if err != nil {
			return nil, err
		}
		return s.ImportBytes(filepath.Base(entry.PackURL), raw, entry.Vendor)
	}

	// Try fast HTTP Range ZIP extraction first!
	progress(fmt.Sprintf("正在按需探测 %s 远程目录结构 (HTTP Range)...", entry.ID))
	algos, rangeErr := s.pullPackViaHTTPRange(ctx, entry, filterKeyword, progress)
	if rangeErr == nil && len(algos) > 0 {
		progress(fmt.Sprintf("已按需拉取 %d 个 .FLM 烧录算法到本地！", len(algos)))
		return algos, nil
	}

	// Only fall back to full .pack download when the server genuinely does NOT support HTTP Range
	// (never download a 300MB pack after a context timeout/cancel or transient Range failure!).
	if !errors.Is(rangeErr, errRangeUnsupported) || ctx.Err() != nil {
		return nil, fmt.Errorf("按需拉取 %s 失败: %w", entry.ID, rangeErr)
	}

	// Fallback: full streaming download of the .pack archive
	progress(fmt.Sprintf("服务器不支持分块 Range (%v)，切换完整下载 %s ...", rangeErr, entry.Name))
	raw, err := s.fetchFullBytes(ctx, entry.PackURL, 400<<20)
	if err != nil {
		return nil, fmt.Errorf("下载算法包 %s 失败: %w", entry.PackURL, err)
	}
	algos, err = s.extractFromPackZipReader(bytes.NewReader(raw), int64(len(raw)), entry.Name, entry.Vendor, "pack-online")
	if err != nil {
		return nil, err
	}
	if filterKeyword != "" {
		algos = filterPulledAlgos(algos, filterKeyword)
	}
	progress(fmt.Sprintf("已完成解析并缓存 %d 个 .FLM 烧录算法！", len(algos)))
	return algos, nil
}

var errRangeUnsupported = errors.New("server does not support HTTP Range ZIP extraction")

func splitFilterKeywords(filterKeyword string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(filterKeyword, func(r rune) bool {
		return r == ',' || r == ';' || r == '|'
	}) {
		k := strings.ToLower(strings.TrimSpace(part))
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

func matchesAnyFilter(text string, keywords []string) bool {
	if len(keywords) == 0 {
		return true
	}
	low := strings.ToLower(text)
	for _, kw := range keywords {
		if kw == "*" || kw == "all" || strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// isExternalBoardFLM identifies large evaluation-board external QSPI/OSPI/FMC/NOR/eMMC/PSRAM flash
// loaders (typically 250KB–1.7MB each) that are not needed for internal MCU Flash programming.
func isExternalBoardFLM(fileName string) bool {
	low := strings.ToLower(filepath.Base(strings.ReplaceAll(fileName, "\\", "/")))
	for _, pat := range []string{
		"qspi", "ospi", "quad_spi", "octo_spi",
		"fmc_", "fmc-", "-eval", "_eval", "-disco", "_disco", "-dk", "_dk", "iot02a",
		"mt25", "mx25", "n25q", "s25fl", "w25q", "is25", "p25q", "mtfc", "aps64",
		"psram", "sdram", "emmc", "ext_flash", "_ext.flm",
	} {
		if strings.Contains(low, pat) {
			return true
		}
	}
	return false
}

func filterPulledAlgos(list []CachedAlgo, kw string) []CachedAlgo {
	kws := splitFilterKeywords(kw)
	if len(kws) == 0 {
		return list
	}
	var filtered []CachedAlgo
	for _, a := range list {
		if matchesAnyFilter(a.FileName+" "+a.DeviceName, kws) {
			filtered = append(filtered, a)
		}
	}
	if len(filtered) > 0 {
		return filtered
	}
	return list
}

func (s *AlgoStore) doHTTPWithRetry(
	ctx context.Context,
	perTryTimeout time.Duration,
	makeReq func(reqCtx context.Context) (*http.Request, error),
) (*http.Response, error) {
	const maxAttempts = 3
	var lastErr error
	useDirect := false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt > 0 {
			backoff := time.Duration(250*attempt) * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}

		reqCtx := ctx
		var cancel context.CancelFunc
		if perTryTimeout > 0 {
			reqCtx, cancel = context.WithTimeout(ctx, perTryTimeout)
		}
		req, err := makeReq(reqCtx)
		if err != nil {
			if cancel != nil {
				cancel()
			}
			return nil, err
		}

		client := s.httpClient
		if useDirect && s.directClient != nil {
			client = s.directClient
		}
		resp, err := client.Do(req)
		if err == nil {
			// Retry transient 5xx / 429 errors, return 2xx/3xx/4xx immediately.
			if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				resp.Body.Close()
				if cancel != nil {
					cancel()
				}
				continue
			}
			if cancel != nil {
				resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
			}
			return resp, nil
		}
		if cancel != nil {
			cancel()
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// If system proxy failed on a non-loopback target, alternate to direct on the next retry.
		if s.directClient != nil {
			useDirect = !useDirect
		}
	}
	return nil, lastErr
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func (s *AlgoStore) fetchFullBytes(ctx context.Context, urlStr string, maxBytes int64) ([]byte, error) {
	resp, err := s.doHTTPWithRetry(ctx, 0, func(reqCtx context.Context) (*http.Request, error) {
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodGet, urlStr, nil)
		if rerr != nil {
			return nil, rerr
		}
		req.Header.Set("User-Agent", "DAPLink-USB-FlashTool/1.0")
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d (%s)", resp.StatusCode, urlStr)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

func (s *AlgoStore) fetchRange(ctx context.Context, urlStr string, start, end int64) ([]byte, int64, error) {
	rangeHdr := fmt.Sprintf("bytes=%d-%d", start, end)
	if start < 0 {
		rangeHdr = fmt.Sprintf("bytes=%d", start)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		resp, err := s.doHTTPWithRetry(ctx, 25*time.Second, func(reqCtx context.Context) (*http.Request, error) {
			req, rerr := http.NewRequestWithContext(reqCtx, http.MethodGet, urlStr, nil)
			if rerr != nil {
				return nil, rerr
			}
			req.Header.Set("User-Agent", "DAPLink-USB-FlashTool/1.0")
			req.Header.Set("Range", rangeHdr)
			return req, nil
		})
		if err != nil {
			return nil, 0, err
		}
		if resp.StatusCode != http.StatusPartialContent {
			status := resp.StatusCode
			resp.Body.Close()
			if status == http.StatusOK || status == http.StatusRequestedRangeNotSatisfiable {
				return nil, 0, fmt.Errorf("%w: HTTP %d", errRangeUnsupported, status)
			}
			return nil, 0, fmt.Errorf("HTTP %d (%s)", status, urlStr)
		}
		var totalSize int64
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if slash := strings.LastIndexByte(cr, '/'); slash >= 0 {
				totalSize, _ = strconv.ParseInt(strings.TrimSpace(cr[slash+1:]), 10, 64)
			}
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if rerr == nil {
			return data, totalSize, nil
		}
		lastErr = rerr
	}
	return nil, 0, lastErr
}

type zipCDEntry struct {
	name             string
	method           uint16
	crc32            uint32
	compressedSize   uint32
	uncompressedSize uint32
	localHdrOffset   uint32
}

func (s *AlgoStore) pullPackViaHTTPRange(
	ctx context.Context,
	pack PackCatalogEntry,
	filterKeyword string,
	progress func(string),
) ([]CachedAlgo, error) {
	// 1. Probe first 4 bytes (`bytes=0-3`) to verify HTTP 206 Range support & obtain exact totalSize
	// (Azure Blob Storage and S3 require explicit start-end ranges rather than suffix `bytes=-65536`).
	head4, totalSize, err := s.fetchRange(ctx, pack.PackURL, 0, 3)
	if err != nil {
		return nil, fmt.Errorf("range probe failed: %w", err)
	}
	if totalSize <= 22 || len(head4) < 4 {
		return nil, fmt.Errorf("%w: missing Content-Range total size", errRangeUnsupported)
	}
	tailStart := totalSize - 65536
	if tailStart < 0 {
		tailStart = 0
	}
	tail, _, err := s.fetchRange(ctx, pack.PackURL, tailStart, totalSize-1)
	if err != nil {
		return nil, fmt.Errorf("tail range fetch failed: %w", err)
	}
	eocdIdx := -1
	for i := len(tail) - 22; i >= 0; i-- {
		if tail[i] == 0x50 && tail[i+1] == 0x4B && tail[i+2] == 0x05 && tail[i+3] == 0x06 {
			eocdIdx = i
			break
		}
	}
	if eocdIdx < 0 {
		return nil, fmt.Errorf("%w: ZIP EOCD not found", errRangeUnsupported)
	}
	cdSize := int64(binary.LittleEndian.Uint32(tail[eocdIdx+12 : eocdIdx+16]))
	cdOffset := int64(binary.LittleEndian.Uint32(tail[eocdIdx+16 : eocdIdx+20]))
	if cdSize <= 0 || cdSize > 12<<20 || cdOffset < 0 || cdOffset+cdSize > totalSize {
		return nil, fmt.Errorf("%w: ZIP64 or out-of-range central directory", errRangeUnsupported)
	}

	var cdBuf []byte
	tailStartOffset := totalSize - int64(len(tail))
	if cdOffset >= tailStartOffset && cdOffset+cdSize <= totalSize {
		rel := cdOffset - tailStartOffset
		cdBuf = tail[rel : rel+cdSize]
	} else {
		cdBuf, _, err = s.fetchRange(ctx, pack.PackURL, cdOffset, cdOffset+cdSize-1)
		if err != nil {
			return nil, err
		}
		if int64(len(cdBuf)) < cdSize {
			return nil, fmt.Errorf("远程 ZIP 中央目录返回长度不足 (期望 %d, 实际 %d)", cdSize, len(cdBuf))
		}
	}

	// 2. Parse Central Directory entries for *.pdsc and *.FLM
	var pdscEntry *zipCDEntry
	var flmEntries []zipCDEntry
	p := cdBuf
	for len(p) >= 46 {
		if binary.LittleEndian.Uint32(p[0:4]) != 0x02014B50 {
			break
		}
		method := binary.LittleEndian.Uint16(p[10:12])
		crc := binary.LittleEndian.Uint32(p[16:20])
		compSz := binary.LittleEndian.Uint32(p[20:24])
		uncompSz := binary.LittleEndian.Uint32(p[24:28])
		nameLen := int(binary.LittleEndian.Uint16(p[28:30]))
		extraLen := int(binary.LittleEndian.Uint16(p[30:32]))
		commentLen := int(binary.LittleEndian.Uint16(p[32:34]))
		localOff := binary.LittleEndian.Uint32(p[42:46])
		if 46+nameLen+extraLen+commentLen > len(p) {
			break
		}
		name := strings.ReplaceAll(string(p[46:46+nameLen]), "\\", "/")
		p = p[46+nameLen+extraLen+commentLen:]

		low := strings.ToLower(name)
		ze := zipCDEntry{
			name:             name,
			method:           method,
			crc32:            crc,
			compressedSize:   compSz,
			uncompressedSize: uncompSz,
			localHdrOffset:   localOff,
		}
		if strings.HasSuffix(low, ".pdsc") && pdscEntry == nil && uncompSz < 8<<20 {
			cp := ze
			pdscEntry = &cp
		} else if strings.HasSuffix(low, ".flm") && uncompSz > 0 && uncompSz < 2<<20 {
			flmEntries = append(flmEntries, ze)
		}
	}
	if len(flmEntries) == 0 {
		return nil, errors.New("该 Pack 包内未包含任何 .FLM 算法文件")
	}

	// Filter FLM entries:
	// 1) If filterKeyword is provided (supports comma-separated keywords), keep matching FLMs.
	// 2) Otherwise skip large external QSPI/OSPI/FMC/NOR eval-board loaders (~1.5MB each!) when internal MCU FLMs exist.
	kws := splitFilterKeywords(filterKeyword)
	wantAll := false
	for _, k := range kws {
		if k == "*" || k == "all" {
			wantAll = true
			break
		}
	}
	if len(kws) > 0 && !wantAll {
		var matched []zipCDEntry
		for _, fe := range flmEntries {
			if matchesAnyFilter(filepath.Base(fe.name), kws) {
				matched = append(matched, fe)
			}
		}
		if len(matched) > 0 {
			flmEntries = matched
		} else {
			// Still skip giant external board loaders when falling back to pack-wide pull.
			kws = nil
		}
	}
	if len(kws) == 0 && !wantAll {
		var internal []zipCDEntry
		for _, fe := range flmEntries {
			if !isExternalBoardFLM(fe.name) {
				internal = append(internal, fe)
			}
		}
		if len(internal) > 0 {
			skipped := len(flmEntries) - len(internal)
			if skipped > 0 {
				progress(fmt.Sprintf("已自动跳过 %d 个外置评估板 QSPI/FMC 算法，精准拉取 %d 个片内 Flash 算法...", skipped, len(internal)))
			}
			flmEntries = internal
		}
	}

	// Prioritize smallest internal Flash algorithms first so primary algorithms land immediately.
	sort.SliceStable(flmEntries, func(i, j int) bool {
		if flmEntries[i].compressedSize != flmEntries[j].compressedSize {
			return flmEntries[i].compressedSize < flmEntries[j].compressedSize
		}
		return strings.ToLower(flmEntries[i].name) < strings.ToLower(flmEntries[j].name)
	})

	// 3. Fetch optional .pdsc metadata in parallel with .FLM entries (short 15s cap so slow .pdsc never stalls download).
	var (
		metaMap map[string]pdscMeta
		pdscWG  sync.WaitGroup
	)
	if pdscEntry != nil {
		pdscWG.Add(1)
		go func(pe zipCDEntry) {
			defer pdscWG.Done()
			pCtx, pCancel := context.WithTimeout(ctx, 15*time.Second)
			defer pCancel()
			if pdscBytes, perr := s.fetchSingleZipEntryViaRange(pCtx, pack.PackURL, pe); perr == nil {
				metaMap = parsePdscAlgoMeta(pdscBytes)
			}
		}(*pdscEntry)
	}

	// 4. Download .FLM entries concurrently (up to 4 parallel workers) with incremental progress.
	type dlResult struct {
		entry zipCDEntry
		raw   []byte
		err   error
	}
	results := make([]dlResult, len(flmEntries))
	workers := min(4, len(flmEntries))
	jobs := make(chan int, len(flmEntries))
	for i := range flmEntries {
		jobs <- i
	}
	close(jobs)

	var (
		dlWG      sync.WaitGroup
		progMu    sync.Mutex
		completed int
	)
	for w := 0; w < workers; w++ {
		dlWG.Add(1)
		go func() {
			defer dlWG.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					results[idx] = dlResult{entry: flmEntries[idx], err: ctx.Err()}
					continue
				}
				fe := flmEntries[idx]
				rawFLM, ferr := s.fetchSingleZipEntryViaRange(ctx, pack.PackURL, fe)
				results[idx] = dlResult{entry: fe, raw: rawFLM, err: ferr}
				progMu.Lock()
				completed++
				curDone := completed
				progMu.Unlock()
				if ferr == nil {
					progress(fmt.Sprintf("已拉取算法 (%d/%d): %s (%d KB)", curDone, len(flmEntries), filepath.Base(fe.name), max(1, len(rawFLM)/1024)))
				}
			}
		}()
	}
	dlWG.Wait()
	pdscWG.Wait()

	// 5. Commit all successfully downloaded .FLM files and ALWAYS persist catalog.json for saved entries!
	var saved []CachedAlgo
	var firstErr error
	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		var mPtr *pdscMeta
		if metaMap != nil {
			if m, ok := metaMap[strings.ToLower(filepath.Base(r.entry.name))]; ok {
				mPtr = &m
			}
		}
		ca, uerr := s.upsertFLM(r.entry.name, r.raw, pack.Vendor, pack.Name, pack.Version, "pack-online", mPtr)
		if uerr == nil {
			saved = append(saved, ca)
		} else if firstErr == nil {
			firstErr = uerr
		}
	}
	if len(saved) > 0 {
		s.mu.Lock()
		_ = s.saveLocked()
		s.mu.Unlock()
		return saved, nil
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, errors.New("未能从远程 Pack 中提取出有效的 ARM .FLM 算法")
}

func (s *AlgoStore) fetchSingleZipEntryViaRange(ctx context.Context, urlStr string, ze zipCDEntry) ([]byte, error) {
	if ze.compressedSize > 12<<20 || ze.uncompressedSize > 16<<20 {
		return nil, errors.New("ZIP 条目大小超出允许上限")
	}
	// Local file header is 30 bytes + filename + extra (typically <= 256 bytes) + compressedSize.
	start := int64(ze.localHdrOffset)
	end := start + 30 + int64(len(ze.name)) + 256 + int64(ze.compressedSize)
	chunk, _, err := s.fetchRange(ctx, urlStr, start, end)
	if err != nil {
		return nil, err
	}
	if len(chunk) < 30 || binary.LittleEndian.Uint32(chunk[0:4]) != 0x04034B50 {
		return nil, errors.New("invalid ZIP local file header")
	}
	fnLen := int(binary.LittleEndian.Uint16(chunk[26:28]))
	exLen := int(binary.LittleEndian.Uint16(chunk[28:30]))
	dataOff := 30 + fnLen + exLen
	compEnd := dataOff + int(ze.compressedSize)
	if compEnd > len(chunk) {
		// Extra field exceeded 256 bytes or short chunk; fetch exact remaining payload
		chunk, _, err = s.fetchRange(ctx, urlStr, start+int64(dataOff), start+int64(dataOff)+int64(ze.compressedSize)-1)
		if err != nil {
			return nil, err
		}
		dataOff = 0
		compEnd = int(ze.compressedSize)
	}
	if dataOff < 0 || compEnd < dataOff || compEnd > len(chunk) {
		return nil, fmt.Errorf("远程服务器返回数据长度不足 (期望 %d 字节，实际 %d 字节)", int(ze.compressedSize), len(chunk)-dataOff)
	}
	compData := chunk[dataOff:compEnd]

	var out []byte
	switch ze.method {
	case 0: // Store
		out = append([]byte(nil), compData...)
	case 8: // Deflate
		fr := flate.NewReader(bytes.NewReader(compData))
		out, err = io.ReadAll(io.LimitReader(fr, int64(ze.uncompressedSize)+1024))
		fr.Close()
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported ZIP compression method %d", ze.method)
	}
	if uint32(len(out)) != ze.uncompressedSize || crc32.ChecksumIEEE(out) != ze.crc32 {
		return nil, errors.New("ZIP entry CRC32 verification failed")
	}
	return out, nil
}

func (s *AlgoStore) extractFromPackZipReader(r io.ReaderAt, size int64, packName, vendor, source string) ([]CachedAlgo, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("解析 .pack ZIP 归档失败: %w", err)
	}

	metaMap := make(map[string]pdscMeta)
	for _, f := range zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), ".pdsc") && f.UncompressedSize64 < 8<<20 {
			if rc, err := f.Open(); err == nil {
				if b, rerr := io.ReadAll(rc); rerr == nil {
					metaMap = parsePdscAlgoMeta(b)
				}
				rc.Close()
			}
			break
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var saved []CachedAlgo
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasSuffix(strings.ToLower(f.Name), ".flm") {
			continue
		}
		if f.UncompressedSize64 == 0 || f.UncompressedSize64 > 2<<20 {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		raw, rerr := io.ReadAll(rc)
		rc.Close()
		if rerr != nil {
			continue
		}
		var mPtr *pdscMeta
		if m, ok := metaMap[strings.ToLower(filepath.Base(f.Name))]; ok {
			mPtr = &m
		}
		if ca, uerr := s.upsertFLMLocked(f.Name, raw, vendor, packName, "", source, mPtr); uerr == nil {
			saved = append(saved, ca)
		}
	}
	if len(saved) == 0 {
		return nil, errors.New("压缩包中未发现任何有效的 ARM .FLM 烧录算法")
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return saved, nil
}

func parsePdscAlgoMeta(pdscXML []byte) map[string]pdscMeta {
	out := make(map[string]pdscMeta)
	type algoAttr struct {
		Name     string `xml:"name,attr"`
		RAMStart string `xml:"RAMstart,attr"`
		RAMSize  string `xml:"RAMsize,attr"`
		Default  string `xml:"default,attr"`
	}
	dec := xml.NewDecoder(bytes.NewReader(pdscXML))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "algorithm" {
			continue
		}
		var a algoAttr
		if err := dec.DecodeElement(&a, &se); err != nil || a.Name == "" {
			continue
		}
		key := strings.ToLower(filepath.Base(strings.ReplaceAll(a.Name, "\\", "/")))
		var m pdscMeta
		if v, ok := parseHexOrDecU32(a.RAMStart); ok {
			m.ramStart = v
		}
		if v, ok := parseHexOrDecU32(a.RAMSize); ok {
			m.ramSize = v
		}
		m.def = a.Default == "1" || strings.EqualFold(a.Default, "true")
		if prev, exists := out[key]; !exists || m.ramSize > prev.ramSize {
			out[key] = m
		}
	}
	return out
}

func parseHexOrDecU32(s string) (uint32, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 0, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

// ScanLocalKeilAndArmPacks scans common Keil MDK and Arm CMSIS-Pack local folders on the PC
// and imports discovered .FLM algorithms into the local store.
func (s *AlgoStore) ScanLocalKeilAndArmPacks() ([]CachedAlgo, error) {
	var roots []string
	if runtime.GOOS == "windows" {
		for ch := 'C'; ch <= 'Z'; ch++ {
			drive := string(ch) + `:\`
			for _, rel := range []string{
				`Keil_v5\ARM\Flash`,
				`Keil_v5\ARM\PACK`,
				`Keil\ARM\Flash`,
				`Keil\ARM\PACK`,
			} {
				cand := filepath.Join(drive, rel)
				if st, err := os.Stat(cand); err == nil && st.IsDir() {
					roots = append(roots, cand)
				}
			}
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			for _, sub := range []string{
				filepath.Join(local, "Arm", "Packs"),
				filepath.Join(local, "Keil_v5", "ARM", "PACK"),
			} {
				if st, err := os.Stat(sub); err == nil && st.IsDir() {
					roots = append(roots, sub)
				}
			}
		}
	}

	if len(roots) == 0 {
		return nil, errors.New("未在本机默认位置检测到 Keil MDK (ARM\\Flash) 或 Arm Packs 目录，请使用「在线拉取」或「导入本地文件」")
	}

	var imported []CachedAlgo
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".flm") {
				return nil
			}
			if len(imported) >= 300 {
				return filepath.SkipAll
			}
			raw, rerr := os.ReadFile(path)
			if rerr != nil || len(raw) == 0 || len(raw) > 2<<20 {
				return nil
			}
			if ca, uerr := s.upsertFLMLocked(d.Name(), raw, "LocalKeil", "Keil_Local", "", "keil-local", nil); uerr == nil {
				imported = append(imported, ca)
			}
			return nil
		})
	}
	if len(imported) > 0 {
		_ = s.saveLocked()
	}
	return imported, nil
}
