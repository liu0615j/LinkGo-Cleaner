package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	AppName    = "链行电脑清理助手"
	AppVersion = "0.1.3"
	basePort   = 18771
)

//go:embed panel.html
var panelHTML []byte

//go:embed icon.png
var iconPNG []byte

type shortcut struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Path  string `json:"path"`
}

type app struct {
	token       string
	port        int
	pointerPath string
	shortcuts   []shortcut
	srv         *http.Server

	showMu     sync.Mutex
	showWindow func()

	mu       sync.Mutex
	scanID   int
	scanning bool
	progress Progress
	result   *ScanResult
	scanErr  string
	cancel   context.CancelFunc
}

func main() {
	noOpen := flag.Bool("no-open", false, "不自动打开面板（测试用）")
	browserFlag := flag.Bool("browser", false, "改用系统浏览器打开面板（排查用）")
	portFlag := flag.Int("port", basePort, "端口")
	flag.Parse()

	// 已有新版独立窗口在运行就把它唤到前面，不再开第二个；
	// 只有旧版在后台时不退回浏览器，直接开新版独立窗口（换个空端口）。
	if !*noOpen && !*browserFlag {
		for p := *portFlag; p < *portFlag+10; p++ {
			if pingInstance(p) && showInstance(p) {
				return
			}
		}
	} else {
		for p := *portFlag; p < *portFlag+10; p++ {
			if pingInstance(p) {
				if *browserFlag {
					openURL(fmt.Sprintf("http://127.0.0.1:%d/", p))
				}
				return
			}
		}
	}

	configDir, err := os.UserConfigDir()
	if err != nil || configDir == "" {
		configDir = os.TempDir()
	}
	a := &app{
		token:       newToken(),
		pointerPath: filepath.Join(configDir, "LinkGoCleaner", "last-move.json"),
		shortcuts:   buildShortcuts(),
	}

	var ln net.Listener
	for p := *portFlag; p < *portFlag+10; p++ {
		// 只监听本机，不对外开放，不联网。
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			ln, a.port = l, p
			break
		}
	}
	if ln == nil {
		fatalBox("端口都被占了，关掉占用端口的软件或重启电脑再试。")
		return
	}

	a.srv = &http.Server{Handler: a.routes()}
	go func() { _ = a.srv.Serve(ln) }()
	url := fmt.Sprintf("http://127.0.0.1:%d/", a.port)
	if *noOpen {
		select {}
	}
	if *browserFlag {
		openURL(url)
		select {}
	}
	// 独立窗口打开面板，不进浏览器；关掉窗口就是退出软件。
	dataDir := filepath.Join(configDir, "LinkGoCleaner")
	if err := runPanelWindow(url, dataDir, a.registerShow); err != nil {
		// 缺 WebView2 Runtime 时退回浏览器，软件照样能用。
		openURL(url)
		select {}
	}
	_ = a.srv.Close()
}

func newToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func pingInstance(port int) bool {
	client := &http.Client{Timeout: 600 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var body struct {
		App string `json:"app"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false
	}
	return body.App == "linkgo-cleaner"
}

func buildShortcuts() []shortcut {
	known := knownFolderPaths()
	home, _ := os.UserHomeDir()
	get := func(key, fallback string) string {
		if p := known[key]; p != "" {
			return p
		}
		if home != "" {
			return filepath.Join(home, fallback)
		}
		return ""
	}
	defs := []shortcut{
		{Key: "downloads", Label: "下载", Path: get("downloads", "Downloads")},
		{Key: "desktop", Label: "桌面", Path: get("desktop", "Desktop")},
		{Key: "documents", Label: "文档", Path: get("documents", "Documents")},
		{Key: "pictures", Label: "图片", Path: get("pictures", "Pictures")},
		{Key: "videos", Label: "视频", Path: get("videos", "Videos")},
	}
	var out []shortcut
	for _, s := range defs {
		if s.Path == "" {
			continue
		}
		if info, err := os.Stat(s.Path); err == nil && info.IsDir() {
			out = append(out, s)
		}
	}
	return out
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handlePanel)
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(iconPNG)
	})
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"app": "linkgo-cleaner", "version": AppVersion})
	})
	mux.HandleFunc("/api/state", a.requireToken(a.handleState))
	mux.HandleFunc("/api/pick-folder", a.requireToken(a.handlePickFolder))
	mux.HandleFunc("/api/scan", a.requireToken(a.handleScan))
	mux.HandleFunc("/api/scan/status", a.requireToken(a.handleScanStatus))
	mux.HandleFunc("/api/scan/cancel", a.requireToken(a.handleScanCancel))
	mux.HandleFunc("/api/move", a.requireToken(a.handleMove))
	mux.HandleFunc("/api/restore", a.requireToken(a.handleRestore))
	mux.HandleFunc("/api/open-trash", a.requireToken(a.handleOpenTrash))
	mux.HandleFunc("/api/window/show", a.handleWindowShow)
	mux.HandleFunc("/api/exit", a.requireToken(a.handleExit))
	return a.guardHost(mux)
}

// guardHost 只接受本机地址的请求，挡住恶意网站借域名绕进来。
func (a *app) guardHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireToken 写操作必须带面板令牌，别的网页就算知道端口也调不动。
func (a *app) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Cleaner-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
			writeErr(w, http.StatusForbidden, "令牌不对，请刷新面板再试")
			return
		}
		next(w, r)
	}
}

func (a *app) handlePanel(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	html := strings.Replace(string(panelHTML), "__CLEANER_TOKEN__", a.token, 1)
	html = strings.Replace(html, "__APP_VERSION__", AppVersion, 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(html))
}

func (a *app) handleState(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	scanning := a.scanning
	a.mu.Unlock()
	writeJSON(w, map[string]any{
		"version":   AppVersion,
		"shortcuts": a.shortcuts,
		"scanning":  scanning,
		"lastMove":  SummarizeLastMove(a.pointerPath),
	})
}

func (a *app) handlePickFolder(w http.ResponseWriter, r *http.Request) {
	path, err := pickFolder()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "打不开文件夹选择窗口，请把文件夹路径粘贴到输入框里")
		return
	}
	writeJSON(w, map[string]any{"path": path})
}

type scanRequest struct {
	Path    string `json:"path"`
	LargeMB int    `json:"largeMB"`
	OldDays int    `json:"oldDays"`
}

func (a *app) handleScan(w http.ResponseWriter, r *http.Request) {
	var req scanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求看不懂，请刷新面板再试")
		return
	}
	root, err := ValidateRoot(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.LargeMB <= 0 {
		req.LargeMB = 100
	}
	if req.OldDays <= 0 {
		req.OldDays = 180
	}

	a.mu.Lock()
	if a.scanning {
		a.mu.Unlock()
		writeErr(w, http.StatusConflict, "正在扫描，先等它扫完或点「取消扫描」")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.scanID++
	scanID := a.scanID
	a.scanning = true
	a.result = nil
	a.scanErr = ""
	a.progress = Progress{Phase: "walking"}
	a.cancel = cancel
	a.mu.Unlock()

	go func() {
		res, serr := Scan(ctx, ScanOptions{
			Root:           root,
			LargeThreshold: int64(req.LargeMB) << 20,
			OldDays:        req.OldDays,
			Now:            time.Now(),
		}, func(p Progress) {
			a.mu.Lock()
			if a.scanID == scanID {
				a.progress = p
			}
			a.mu.Unlock()
		})
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.scanID != scanID {
			return
		}
		a.scanning = false
		a.cancel = nil
		if serr != nil {
			a.scanErr = serr.Error()
			return
		}
		a.result = res
		if res.Cancelled {
			a.progress.Phase = "cancelled"
		} else {
			a.progress.Phase = "done"
		}
	}()

	writeJSON(w, map[string]any{"scanId": scanID, "root": root})
}

func (a *app) handleScanStatus(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	resp := map[string]any{
		"scanId":   a.scanID,
		"scanning": a.scanning,
		"progress": a.progress,
		"error":    a.scanErr,
	}
	if a.result != nil {
		resp["result"] = a.result
	}
	writeJSON(w, resp)
}

func (a *app) handleScanCancel(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	writeJSON(w, map[string]any{"ok": true})
}

type moveRequest struct {
	ScanID int      `json:"scanId"`
	IDs    []string `json:"ids"`
}

func (a *app) handleMove(w http.ResponseWriter, r *http.Request) {
	var req moveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求看不懂，请刷新面板再试")
		return
	}
	a.mu.Lock()
	if a.scanning {
		a.mu.Unlock()
		writeErr(w, http.StatusConflict, "正在扫描，扫完再移动")
		return
	}
	if a.result == nil || req.ScanID != a.scanID {
		a.mu.Unlock()
		writeErr(w, http.StatusConflict, "清单已经过期，请重新扫描")
		return
	}
	result := a.result
	a.mu.Unlock()

	byID := map[string]Item{}
	for _, it := range result.Items {
		byID[it.ID] = it
	}
	var chosen []Item
	seen := map[string]bool{}
	for _, id := range req.IDs {
		it, ok := byID[id]
		if !ok {
			writeErr(w, http.StatusBadRequest, "清单里没有这个文件，请重新扫描")
			return
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		chosen = append(chosen, it)
	}
	if len(chosen) == 0 {
		writeErr(w, http.StatusBadRequest, "还没勾选要移动的文件")
		return
	}
	// 安全底线：同一组重复文件不能全部移走，至少留一份在原地。
	groupTotal := map[int]int{}
	for _, it := range result.Items {
		if it.DupGroup > 0 {
			groupTotal[it.DupGroup]++
		}
	}
	groupChosen := map[int]int{}
	for _, it := range chosen {
		if it.DupGroup > 0 {
			groupChosen[it.DupGroup]++
		}
	}
	for g, n := range groupChosen {
		if n >= groupTotal[g] {
			writeErr(w, http.StatusBadRequest, "有一组重复文件被全部勾选了，每组至少留一份没勾选的在原地")
			return
		}
	}

	report, err := MoveToTrash(result.Root, chosen, time.Now(), a.pointerPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 移动后清单失效，强制重新扫描，免得对着旧清单再操作。
	a.mu.Lock()
	a.result = nil
	a.scanID++
	a.mu.Unlock()

	writeJSON(w, map[string]any{
		"report":   report,
		"lastMove": SummarizeLastMove(a.pointerPath),
	})
}

func (a *app) handleRestore(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.scanning {
		a.mu.Unlock()
		writeErr(w, http.StatusConflict, "正在扫描，扫完再恢复")
		return
	}
	a.mu.Unlock()
	report, err := RestoreLast(a.pointerPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a.mu.Lock()
	a.result = nil
	a.scanID++
	a.mu.Unlock()
	writeJSON(w, map[string]any{
		"report":   report,
		"lastMove": SummarizeLastMove(a.pointerPath),
	})
}

func (a *app) handleOpenTrash(w http.ResponseWriter, r *http.Request) {
	summary := SummarizeLastMove(a.pointerPath)
	if !summary.HasRecord || summary.TrashDir == "" {
		writeErr(w, http.StatusBadRequest, "还没有移动记录，先扫描并移动一次")
		return
	}
	if _, err := os.Stat(summary.TrashDir); err != nil {
		writeErr(w, http.StatusBadRequest, "「"+TrashDirName+"」文件夹已经不在了（可能已被删掉）")
		return
	}
	openFolder(summary.TrashDir)
	writeJSON(w, map[string]any{"ok": true})
}

func (a *app) handleExit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true})
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = a.srv.Close()
		os.Exit(0)
	}()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
}

// showInstance 请已运行的实例把独立窗口唤到前面；旧版没有这个接口返回 false。
func showInstance(port int) bool {
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/window/show", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (a *app) registerShow(show func()) {
	a.showMu.Lock()
	a.showWindow = show
	a.showMu.Unlock()
}

func (a *app) handleWindowShow(w http.ResponseWriter, r *http.Request) {
	a.showMu.Lock()
	show := a.showWindow
	a.showMu.Unlock()
	if show == nil {
		http.NotFound(w, r)
		return
	}
	show()
	writeJSON(w, map[string]any{"ok": true})
}
