package main

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

func buildTestFLMForGUI(devName string, devAddr, devSize uint32) []byte {
	code := make([]byte, 0x100)
	binary.LittleEndian.PutUint16(code[0x00:], 0x2000)
	binary.LittleEndian.PutUint16(code[0x02:], 0x4770)
	binary.LittleEndian.PutUint16(code[0x04:], 0x2000)
	binary.LittleEndian.PutUint16(code[0x06:], 0x4770)
	binary.LittleEndian.PutUint16(code[0x08:], 0x2000)
	binary.LittleEndian.PutUint16(code[0x0A:], 0x4770)

	fd := code[0x20:]
	binary.LittleEndian.PutUint16(fd[0:2], 0x0101)
	copy(fd[2:130], []byte(devName))
	binary.LittleEndian.PutUint16(fd[130:132], 1)
	binary.LittleEndian.PutUint32(fd[132:136], devAddr)
	binary.LittleEndian.PutUint32(fd[136:140], devSize)
	binary.LittleEndian.PutUint32(fd[140:144], 256)
	fd[148] = 0xFF
	binary.LittleEndian.PutUint32(fd[152:156], 500)
	binary.LittleEndian.PutUint32(fd[156:160], 2000)
	binary.LittleEndian.PutUint32(fd[160:164], 1024)
	binary.LittleEndian.PutUint32(fd[164:168], 0)
	binary.LittleEndian.PutUint32(fd[168:172], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(fd[172:176], 0xFFFFFFFF)

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	addStr := func(s string) uint32 {
		o := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return o
	}
	nCode := addStr("PrgCode")
	nSym := addStr(".symtab")
	nStr := addStr(".strtab")

	var symBuf bytes.Buffer
	putSym := func(name string, val uint32, info uint8, sh uint16) {
		var noff uint32
		if name != "" {
			noff = addStr(name)
		}
		var e [16]byte
		binary.LittleEndian.PutUint32(e[0:4], noff)
		binary.LittleEndian.PutUint32(e[4:8], val)
		binary.LittleEndian.PutUint32(e[8:12], 4)
		e[12] = info
		binary.LittleEndian.PutUint16(e[14:16], sh)
		symBuf.Write(e[:])
	}
	putSym("", 0, 0, 0)
	putSym("Init", 0x00|1, 0x12, 1)
	putSym("EraseSector", 0x04|1, 0x12, 1)
	putSym("ProgramPage", 0x08|1, 0x12, 1)
	putSym("FlashDevice", 0x20, 0x11, 1)

	const codeOff = 0x60
	symOff := codeOff + len(code)
	strOff := symOff + symBuf.Len()
	shOff := (strOff + strtab.Len() + 3) & ^3

	elfBytes := make([]byte, shOff+4*40)
	copy(elfBytes[0:4], []byte{0x7F, 'E', 'L', 'F'})
	elfBytes[4], elfBytes[5], elfBytes[6] = 1, 1, 1
	binary.LittleEndian.PutUint16(elfBytes[16:18], 2)
	binary.LittleEndian.PutUint16(elfBytes[18:20], 40)
	binary.LittleEndian.PutUint32(elfBytes[20:24], 1)
	binary.LittleEndian.PutUint32(elfBytes[28:32], 52)
	binary.LittleEndian.PutUint32(elfBytes[32:36], uint32(shOff))
	binary.LittleEndian.PutUint16(elfBytes[40:42], 52)
	binary.LittleEndian.PutUint16(elfBytes[42:44], 32)
	binary.LittleEndian.PutUint16(elfBytes[44:46], 1)
	binary.LittleEndian.PutUint16(elfBytes[46:48], 40)
	binary.LittleEndian.PutUint16(elfBytes[48:50], 4)
	binary.LittleEndian.PutUint16(elfBytes[50:52], 3)

	ph := elfBytes[52:84]
	binary.LittleEndian.PutUint32(ph[0:4], 1)
	binary.LittleEndian.PutUint32(ph[4:8], codeOff)
	binary.LittleEndian.PutUint32(ph[16:20], uint32(len(code)))
	binary.LittleEndian.PutUint32(ph[20:24], uint32(len(code)))
	binary.LittleEndian.PutUint32(ph[24:28], 5)

	copy(elfBytes[codeOff:], code)
	copy(elfBytes[symOff:], symBuf.Bytes())
	copy(elfBytes[strOff:], strtab.Bytes())

	putSh := func(idx int, nm, tp, fl, off, sz, lk, es uint32) {
		s := elfBytes[shOff+idx*40 : shOff+(idx+1)*40]
		binary.LittleEndian.PutUint32(s[0:4], nm)
		binary.LittleEndian.PutUint32(s[4:8], tp)
		binary.LittleEndian.PutUint32(s[8:12], fl)
		binary.LittleEndian.PutUint32(s[16:20], off)
		binary.LittleEndian.PutUint32(s[20:24], sz)
		binary.LittleEndian.PutUint32(s[24:28], lk)
		binary.LittleEndian.PutUint32(s[36:40], es)
	}
	putSh(1, nCode, 1, 6, codeOff, uint32(len(code)), 0, 0)
	putSh(2, nSym, 2, 0, uint32(symOff), uint32(symBuf.Len()), 3, 16)
	putSh(3, nStr, 3, 0, uint32(strOff), uint32(strtab.Len()), 0, 0)
	return elfBytes
}

func TestGUIFlashParseHexAndOnlinePackPullAPI(t *testing.T) {
	tmp := t.TempDir()
	store, err := NewProfileStore(filepath.Join(tmp, "profiles.json"))
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}
	runner := NewBridgeRunner("")
	flashSvc, err := NewFlashService(store, runner, filepath.Join(tmp, "algos"))
	if err != nil {
		t.Fatalf("NewFlashService: %v", err)
	}
	app := &guiApp{
		hostAddr:   "127.0.0.1:18999",
		token:      "test-token-123456",
		store:      store,
		runner:     runner,
		flash:      flashSvc,
		shutdownCh: make(chan struct{}),
	}
	h := app.handler()

	// 1. Test /api/flash/parse-hex with Intel HEX
	hexContent := ":020000040800F2\n:0400000078563412E8\n:00000001FF\n"
	body, _ := json.Marshal(map[string]any{
		"fileName":   "firmware.hex",
		"dataBase64": base64.StdEncoding.EncodeToString([]byte(hexContent)),
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/flash/parse-hex", bytes.NewReader(body))
	req.Host = "127.0.0.1:18999"
	req.Header.Set(sessionHeaderName, app.token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("parse-hex failed (%d): %s", rec.Code, rec.Body.String())
	}

	// 2. Host a mock CMSIS-Pack (.pack) HTTP server and test /api/algos/pull
	var packBuf bytes.Buffer
	zw := zip.NewWriter(&packBuf)
	wf, _ := zw.Create("Flash/STM32F10x_128.FLM")
	_, _ = wf.Write(buildTestFLMForGUI("STM32F10x Med-density Flash", 0x08000000, 128*1024))
	_ = zw.Close()
	packBytes := packBuf.Bytes()

	packSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "Test.STM32F1xx_DFP.1.0.0.pack", time.Time{}, bytes.NewReader(packBytes))
	}))
	defer packSrv.Close()

	pullBody, _ := json.Marshal(map[string]any{
		"packIdOrUrl": fmt.Sprintf("%s/Test.STM32F1xx_DFP.1.0.0.pack", packSrv.URL),
	})
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/algos/pull", bytes.NewReader(pullBody))
	req2.Host = "127.0.0.1:18999"
	req2.Header.Set(sessionHeaderName, app.token)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("algos/pull failed (%d): %s", rec2.Code, rec2.Body.String())
	}
	if len(flashSvc.algoStore.List()) != 1 {
		t.Fatalf("expected 1 cached FLM in store, got %d", len(flashSvc.algoStore.List()))
	}

	// 3. Test /api/flash/select-chip: STM32F103C8 hits cached local FLM, STM32G030C8 hits built-in direct!
	selBody, _ := json.Marshal(map[string]any{"chipId": "STM32F103C8", "allowOnlinePull": false})
	req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/flash/select-chip", bytes.NewReader(selBody))
	req3.Host = "127.0.0.1:18999"
	req3.Header.Set(sessionHeaderName, app.token)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || !bytes.Contains(rec3.Body.Bytes(), []byte(`"strategy":"local_flm"`)) {
		t.Fatalf("select-chip STM32F103C8 failed (%d): %s", rec3.Code, rec3.Body.String())
	}

	selG0, _ := json.Marshal(map[string]any{"chipId": "STM32G030C8", "allowOnlinePull": false})
	req4 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/flash/select-chip", bytes.NewReader(selG0))
	req4.Host = "127.0.0.1:18999"
	req4.Header.Set(sessionHeaderName, app.token)
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK || !bytes.Contains(rec4.Body.Bytes(), []byte(`"strategy":"builtin_direct"`)) {
		t.Fatalf("select-chip STM32G030C8 failed (%d): %s", rec4.Code, rec4.Body.String())
	}

	// 4. Test /api/flash/hex-view (both dump & ihex) and /api/flash/export
	req5 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/flash/hex-view?source=loaded&mode=dump&find=78563412", nil)
	req5.Host = "127.0.0.1:18999"
	req5.Header.Set(sessionHeaderName, app.token)
	rec5 := httptest.NewRecorder()
	h.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusOK || !bytes.Contains(rec5.Body.Bytes(), []byte(`"bytesHex":"78563412"`)) {
		t.Fatalf("hex-view dump/find failed (%d): %s", rec5.Code, rec5.Body.String())
	}

	req6 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/flash/hex-view?source=loaded&mode=ihex", nil)
	req6.Host = "127.0.0.1:18999"
	req6.Header.Set(sessionHeaderName, app.token)
	rec6 := httptest.NewRecorder()
	h.ServeHTTP(rec6, req6)
	if rec6.Code != http.StatusOK || !bytes.Contains(rec6.Body.Bytes(), []byte(":0400000078563412E8")) {
		t.Fatalf("hex-view ihex failed (%d): %s", rec6.Code, rec6.Body.String())
	}

	req7 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/flash/export?source=loaded&format=hex", nil)
	req7.Host = "127.0.0.1:18999"
	req7.Header.Set(sessionHeaderName, app.token)
	rec7 := httptest.NewRecorder()
	h.ServeHTTP(rec7, req7)
	if rec7.Code != http.StatusOK || !bytes.Contains(rec7.Body.Bytes(), []byte(":00000001FF")) {
		t.Fatalf("export hex failed (%d): %s", rec7.Code, rec7.Body.String())
	}

	// 5. Regression: BIN parse + /api/flash/rebase-bin to 0x00000000 + Chinese filename RFC 5987 export + Bootstrap loadedImage!
	binBody, _ := json.Marshal(map[string]any{
		"fileName":    "测试固件.bin",
		"dataBase64":  base64.StdEncoding.EncodeToString([]byte{0x11, 0x22, 0x33, 0x44}),
		"binBaseAddr": "0x08000000",
		"mode":        "ihex",
	})
	reqBin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/flash/parse-hex", bytes.NewReader(binBody))
	reqBin.Host = "127.0.0.1:18999"
	reqBin.Header.Set(sessionHeaderName, app.token)
	recBin := httptest.NewRecorder()
	h.ServeHTTP(recBin, reqBin)
	if recBin.Code != http.StatusOK || !bytes.Contains(recBin.Body.Bytes(), []byte(`"mode":"ihex"`)) {
		t.Fatalf("parse-hex BIN with mode=ihex failed (%d): %s", recBin.Code, recBin.Body.String())
	}

	rebaseBody, _ := json.Marshal(map[string]any{"binBaseAddr": "0x00000000", "mode": "ihex"})
	reqRebase := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/flash/rebase-bin", bytes.NewReader(rebaseBody))
	reqRebase.Host = "127.0.0.1:18999"
	reqRebase.Header.Set(sessionHeaderName, app.token)
	recRebase := httptest.NewRecorder()
	h.ServeHTTP(recRebase, reqRebase)
	if recRebase.Code != http.StatusOK || !bytes.Contains(recRebase.Body.Bytes(), []byte(`"lowestAddress":0`)) {
		t.Fatalf("rebase-bin to 0x00000000 failed (%d): %s", recRebase.Code, recRebase.Body.String())
	}

	// Export Chinese filename must emit RFC 5987 filename*=UTF-8''...
	reqExpCN := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18999/api/flash/export?source=loaded&format=hex", nil)
	reqExpCN.Host = "127.0.0.1:18999"
	reqExpCN.Header.Set(sessionHeaderName, app.token)
	recExpCN := httptest.NewRecorder()
	h.ServeHTTP(recExpCN, reqExpCN)
	cd := recExpCN.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "filename*=UTF-8''") {
		t.Fatalf("expected RFC 5987 UTF-8 Content-Disposition for Chinese filename, got %q", cd)
	}

	// Bootstrap snapshot must expose loadedImage summary so refreshing page preserves flashability!
	boot := flashSvc.BootstrapSnapshot()
	if boot["loadedImage"] == nil {
		t.Fatalf("expected BootstrapSnapshot to include loadedImage summary")
	}

	// 6. Regression: Reject swapping file while flash job is busy (409 Conflict)
	flashSvc.mu.Lock()
	flashSvc.busy = true
	flashSvc.mu.Unlock()
	reqBusy := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/flash/parse-hex", bytes.NewReader(binBody))
	reqBusy.Host = "127.0.0.1:18999"
	reqBusy.Header.Set(sessionHeaderName, app.token)
	recBusy := httptest.NewRecorder()
	h.ServeHTTP(recBusy, reqBusy)
	flashSvc.mu.Lock()
	flashSvc.busy = false
	flashSvc.mu.Unlock()
	if recBusy.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when replacing firmware while busy, got %d", recBusy.Code)
	}

	// 7. Regression: buildProtectionPatch rejects OptionHex without OptionAlgo (#14) and rejects 0xCC (#4)
	if _, err := buildProtectionPatch(flashSvc.algoStore, "keep", "keep", 0, 0, "", "", "A5 5A"); err == nil {
		t.Fatalf("expected error when OptionHex is set without OptionAlgo")
	}
	algos := flashSvc.algoStore.List()
	if _, err := buildProtectionPatch(flashSvc.algoStore, "keep", "keep", 0, 0, "", algos[0].ID, "CC 33 FF 00"); err == nil {
		t.Fatalf("expected 0xCC in raw OptionBytes to be blocked")
	}

	// 8. Regression: multipart/form-data upload to /api/algos/import (large .pack support!)
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	fw, _ := mw.CreateFormFile("file", "TestMultipart.pack")
	_, _ = fw.Write(packBytes)
	_ = mw.Close()
	reqMP := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18999/api/algos/import", &mp)
	reqMP.Host = "127.0.0.1:18999"
	reqMP.Header.Set(sessionHeaderName, app.token)
	reqMP.Header.Set("Content-Type", mw.FormDataContentType())
	recMP := httptest.NewRecorder()
	h.ServeHTTP(recMP, reqMP)
	if recMP.Code != http.StatusOK {
		t.Fatalf("multipart /api/algos/import failed (%d): %s", recMP.Code, recMP.Body.String())
	}

	// 9. Regression: default GUI algo dir matches CLI flashalgo.DefaultAlgoDir()!
	defaultSvc, err := NewFlashService(store, runner, "")
	if err != nil {
		t.Fatalf("NewFlashService default dir: %v", err)
	}
	if defaultSvc.algoStore.Dir() != flashalgo.DefaultAlgoDir() {
		t.Fatalf("GUI algo dir %q != CLI DefaultAlgoDir %q", defaultSvc.algoStore.Dir(), flashalgo.DefaultAlgoDir())
	}
}
