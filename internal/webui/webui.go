// Package webui 提供内嵌的图形界面。
//
// 界面是一份 HTML，用 //go:embed 编进二进制，启动时只在 127.0.0.1 上开一个
// 本地服务，再用系统浏览器打开。仍然是单文件分发、零运行时依赖。
package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/HMuSeaB/wintuner/internal/autostart"
	"github.com/HMuSeaB/wintuner/internal/ctxmenu"
	"github.com/HMuSeaB/wintuner/internal/diag"
	"github.com/HMuSeaB/wintuner/internal/elevate"
	"github.com/HMuSeaB/wintuner/internal/inject"
	"github.com/HMuSeaB/wintuner/internal/netdiag"
	"github.com/HMuSeaB/wintuner/internal/nodescan"
	"github.com/HMuSeaB/wintuner/internal/overlays"
	"github.com/HMuSeaB/wintuner/internal/shell"
	"github.com/HMuSeaB/wintuner/internal/tools"
)

//go:embed assets/index.html
var assets embed.FS

// Options 是构造服务端的输入。
type Options struct {
	Version string
	Addr    string // 留空则用 127.0.0.1:0
	Token   string // 留空则随机生成

	// IdleTimeout 是无人访问后自动关闭的等待时长，0 表示不自动关闭。
	//
	// 存在的理由：界面跑在浏览器里，用户直接关掉标签页时服务端无从知晓。
	// 双击启动时进程没有控制台窗口，少了这个兜底，残留进程只能去任务管理器收拾。
	IdleTimeout time.Duration
}

// Server 是内嵌界面的本地服务端。
type Server struct {
	opts  Options
	token string

	ln   net.Listener
	http *http.Server

	// nodeScan 是节点批量测速的状态机。
	// 挂在 Server 上而不是每次新建：扫描要跑几分钟，
	// 界面靠轮询同一份状态拿进度。
	nodeScan *nodescan.Scanner

	mu         sync.Mutex
	lastActive time.Time

	done     chan struct{}
	doneOnce sync.Once
}

// New 构造服务端，尚未开始监听。
func New(opts Options) (*Server, error) {
	token := opts.Token
	if token == "" {
		var buf [16]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, fmt.Errorf("生成访问令牌失败: %w", err)
		}
		token = hex.EncodeToString(buf[:])
	}
	return &Server{
		opts:       opts,
		token:      token,
		nodeScan:   nodescan.NewScanner(),
		lastActive: time.Now(),
		done:       make(chan struct{}),
	}, nil
}

// Start 开始监听。
func (s *Server) Start() error {
	addr := s.opts.Addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("无法监听 %s: %w", addr, err)
	}
	s.ln = ln

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/state", s.guard(s.handleState))
	mux.HandleFunc("/api/toggle", s.guard(s.handleToggle))
	mux.HandleFunc("/api/diag", s.guard(s.handleDiag))
	mux.HandleFunc("/api/now", s.guard(s.handleNow))
	mux.HandleFunc("/api/repeated", s.guard(s.handleRepeated))
	mux.HandleFunc("/api/reveal", s.guard(s.handleReveal))
	mux.HandleFunc("/api/clean-candidates", s.guard(s.handleCleanCandidates))
	mux.HandleFunc("/api/ctxmenu", s.guard(s.handleCtxMenuToggle))
	mux.HandleFunc("/api/menu-style", s.guard(s.handleMenuStyle))
	mux.HandleFunc("/api/tools", s.guard(s.handleTools))
	mux.HandleFunc("/api/tools/run", s.guard(s.handleToolRun))
	mux.HandleFunc("/api/netdiag", s.guard(s.handleNetDiag))
	mux.HandleFunc("/api/nodes", s.guard(s.handleNodes))
	mux.HandleFunc("/api/nodes/scan", s.guard(s.handleNodeScan))
	mux.HandleFunc("/api/nodes/progress", s.guard(s.handleNodeProgress))
	mux.HandleFunc("/api/nodes/select", s.guard(s.handleNodeSelect))
	mux.HandleFunc("/api/restart-explorer", s.guard(s.handleRestartExplorer))
	mux.HandleFunc("/api/kill", s.guard(s.handleKill))
	mux.HandleFunc("/api/elevate", s.guard(s.handleElevate))
	mux.HandleFunc("/api/quit", s.guard(s.handleQuit))
	mux.HandleFunc("/api/ping", s.guard(s.handlePing))

	s.http = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Second, // 采样接口可能跑几秒
	}
	go func() { _ = s.http.Serve(ln) }()
	go s.watchIdle()
	return nil
}

// URL 返回带令牌的访问地址。
func (s *Server) URL() string {
	return fmt.Sprintf("http://%s/?t=%s", s.ln.Addr().String(), s.token)
}

// Addr 返回实际监听地址。
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Done 在界面请求关闭或空闲超时后关闭。
func (s *Server) Done() <-chan struct{} { return s.done }

// Shutdown 停止服务。
func (s *Server) Shutdown() {
	s.doneOnce.Do(func() {
		close(s.done)
		if s.http != nil {
			_ = s.http.Close()
		}
	})
}

// touch 记录一次活动，供空闲判定使用。
func (s *Server) touch() {
	s.mu.Lock()
	s.lastActive = time.Now()
	s.mu.Unlock()
}

// watchIdle 在长时间无人访问后关闭服务。
func (s *Server) watchIdle() {
	d := s.opts.IdleTimeout
	if d <= 0 {
		return
	}
	// 检查间隔取超时的四分之一，误差不超过 25%；
	// 下限只为让测试跑得快，真实取值（分钟级）不受影响。
	tick := d / 4
	if tick < 100*time.Millisecond {
		tick = 100 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()

	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			s.mu.Lock()
			idle := time.Since(s.lastActive)
			s.mu.Unlock()
			if idle >= d {
				s.Shutdown()
				return
			}
		}
	}
}

// guard 校验令牌。
//
// 防本地 CSRF：任何网页都能向 127.0.0.1 发请求，但没有令牌就调不动接口。
func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.touch()
		got := r.Header.Get("X-Wintuner-Token")
		if got == "" {
			got = r.URL.Query().Get("t")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			writeErr(w, http.StatusForbidden, "令牌无效")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.touch()
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	// 首页也要校验令牌：否则任何网页都能把它嵌进 iframe 里诱导点击。
	got := r.URL.Query().Get("t")
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("令牌无效。请通过 wintuner gui 重新打开界面。\n"))
		return
	}

	page, err := assets.ReadFile("assets/index.html")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "界面资源缺失")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- 数据形状 ----------

// State 是界面首屏所需的全部数据。
type State struct {
	Version    string             `json:"version"`
	Admin      bool               `json:"admin"`
	ParkingDir string             `json:"parkingDir"`
	Overlays   []overlays.Item    `json:"overlays"`
	Injections []inject.Provider  `json:"injections"`
	Items      []autostart.Item   `json:"items"`
	CtxMenu    []ctxmenu.Item     `json:"ctxMenu"`
	MenuStyle  ctxmenu.StyleState `json:"menuStyle"`
	// Warnings 收集各来源读失败的原因，界面上要如实显示，
	// 不能让用户以为"没列出就是没有"。
	Warnings []string `json:"warnings"`
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	st := State{
		Version:    s.opts.Version,
		Admin:      elevate.IsAdmin(),
		ParkingDir: autostart.ParkingDir(),
	}

	if v, err := overlays.List(); err == nil {
		st.Overlays = v
	} else {
		st.Warnings = append(st.Warnings, "图标叠加读取失败: "+err.Error())
	}

	if v, err := inject.List(); err == nil {
		st.Injections = v
	} else {
		st.Warnings = append(st.Warnings, "Winsock 提供程序读取失败: "+err.Error())
	}

	// 右键菜单不需要提权就能读（多数项在 HKCU 下）。
	if v, err := ctxmenu.List(); err == nil {
		st.CtxMenu = v
	} else {
		st.Warnings = append(st.Warnings, "右键菜单读取失败: "+err.Error())
	}

	if v, err := ctxmenu.ReadStyle(); err == nil {
		st.MenuStyle = v
	} else {
		st.Warnings = append(st.Warnings, "菜单样式读取失败: "+err.Error())
	}

	// 启动项扫描较慢（要跑 schtasks、枚举上千个服务子键），
	// 单独失败不拖累其它两块。
	if v, err := autostart.Scan(); err == nil {
		st.Items = v
	} else {
		st.Warnings = append(st.Warnings, "启动项扫描失败: "+err.Error())
	}

	writeJSON(w, st)
}

// toggleRequest 是启用 / 禁用的请求。
type toggleRequest struct {
	// Kind 决定作用于哪一类：autostart / overlay / injection
	Kind string `json:"kind"`
	ID   string `json:"id"`
	// Enable 为 true 是启用，false 是禁用。
	Enable bool `json:"enable"`
}

func (s *Server) handleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req toggleRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if req.ID == "" {
		writeErr(w, http.StatusBadRequest, "缺少标识")
		return
	}

	var err error
	switch req.Kind {
	case "autostart":
		if req.Enable {
			err = autostart.Enable(req.ID)
		} else {
			err = autostart.Disable(req.ID)
		}
	case "overlay":
		if req.Enable {
			err = overlays.Enable(req.ID)
		} else {
			err = overlays.Disable(req.ID)
		}
	case "injection":
		if req.Enable {
			err = inject.Enable(req.ID)
		} else {
			err = inject.Disable(req.ID)
		}
	default:
		writeErr(w, http.StatusBadRequest, "未知类别: "+req.Kind)
		return
	}
	if err != nil {
		// 权限不足是最常见的一类失败，给出可操作的提示而不是干巴巴的错误码。
		msg := err.Error()
		if !elevate.IsAdmin() && strings.Contains(strings.ToLower(msg), "access is denied") {
			msg = "需要管理员权限：请以管理员身份重新运行 wintuner"
		}
		writeErr(w, http.StatusBadRequest, msg)
		return
	}

	// 回一份最新状态，界面不用再单独刷新一次。
	s.handleState(w, r)
}

// diagRequest 控制诊断范围。
type diagRequest struct {
	SampleMS int `json:"sampleMs"`
}

// diagResponse 是诊断接口的返回。
type diagResponse struct {
	Explorer diag.ExplorerStat `json:"explorer"`
	Repeated []diag.Group      `json:"repeated"`
	Modules  []diag.Module     `json:"modules"`
	// ModulesErr 非空表示模块枚举失败（通常是没提权），界面要如实说明，
	// 不能让用户以为"没有第三方扩展"。
	ModulesErr string `json:"modulesErr,omitempty"`
	Admin      bool   `json:"admin"`
}

func (s *Server) handleDiag(w http.ResponseWriter, r *http.Request) {
	ms := 2000
	if r.Method == http.MethodPost {
		var req diagRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err == nil && req.SampleMS > 0 {
			ms = req.SampleMS
		}
	}
	// 采样别太长，否则浏览器会觉得请求挂了。
	if ms > 10000 {
		ms = 10000
	}
	if ms < 300 {
		ms = 300
	}

	explorer, err := diag.SampleExplorer(ms)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	res := diagResponse{Explorer: explorer, Admin: elevate.IsAdmin()}

	// 重复进程统计失败不致命，主数据仍要返回。
	if groups, err := diag.RepeatedProcesses(6); err == nil {
		res.Repeated = groups
	}

	// 模块枚举只取第三方的——Windows 自带的三百多个中文没什么信息量。
	if mods, err := diag.ExplorerModules(); err == nil {
		for _, m := range mods {
			if !m.Builtin {
				res.Modules = append(res.Modules, m)
			}
		}
	} else {
		res.ModulesErr = err.Error()
	}

	writeJSON(w, res)
}

// handleCtxMenuToggle 隐藏 / 还原一条右键菜单项。
//
// 用 LegacyDisable 实现隐藏（原键不动），所以还原只要删掉那个值，
// 不存在"重建注册表键丢数据"的风险。
func (s *Server) handleCtxMenuToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req toggleRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if req.ID == "" {
		writeErr(w, http.StatusBadRequest, "缺少标识")
		return
	}

	var err error
	if req.Enable {
		err = ctxmenu.Show(req.ID)
	} else {
		err = ctxmenu.Hide(req.ID)
	}
	if err != nil {
		msg := err.Error()
		if !elevate.IsAdmin() && strings.Contains(strings.ToLower(msg), "access is denied") {
			msg = "需要管理员权限：请以管理员身份重新运行 wintuner"
		}
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	s.handleState(w, r)
}

// styleRequest 请求切换右键菜单样式。
type styleRequest struct {
	// Classic 为 true 切到旧版完整菜单，false 切回 Win11 默认。
	Classic bool `json:"classic"`
	// AllUsers 为 true 时同时改 HKLM（影响这台机器的所有用户）。
	AllUsers bool `json:"allUsers"`
}

// handleMenuStyle 切换右键菜单的显示样式。
func (s *Server) handleMenuStyle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req styleRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}

	style := ctxmenu.StyleDefault
	if req.Classic {
		style = ctxmenu.StyleClassic
	}
	if err := ctxmenu.SetStyle(style, req.AllUsers); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.handleState(w, r)
}

// killRequest 请求结束一组同名进程。
type killRequest struct {
	Name string `json:"name"`
}

// handleNow 返回 Explorer 的即时负载，供界面轮询。
//
// 单独一个短采样接口而不是复用 /api/diag：诊断要跑 schtasks、枚举上千个
// 服务子键，几百毫秒起步；而"现在卡不卡"要的是轻量、可频繁调用的读数。
func (s *Server) handleNow(w http.ResponseWriter, r *http.Request) {
	now, err := diag.SampleExplorerLight()
	if err != nil {
		// 这里不返回错误码：explorer 短暂不在（正在重启、或恰好被结束）
		// 是正常现象，界面按"未运行"显示即可，不该让轮询报错。
		writeJSON(w, map[string]any{
			"running": false,
			"verdict": "资源管理器未在运行（可能正在重启）",
		})
		return
	}

	// 顺手数一下"孤儿扩展"（注册在外壳里、但主人没在跑的那些）。
	// 这个数字是负载偏高的直接线索，放在轮询里才能在卡之前就提醒到。
	out := map[string]any{
		"running":    true,
		"pid":        now.PID,
		"threads":    now.Threads,
		"cpuPercent": now.CPUPercent,
		"cpuCores":   now.CPUCores,
		"sampleMs":   now.SampleMS,
		"verdict":    now.Verdict,
	}
	if mods, err := diag.ExplorerModules(); err == nil {
		orphans := 0
		for _, m := range mods {
			if !m.Builtin && m.Orphan {
				orphans++
			}
		}
		out["orphans"] = orphans
	}
	writeJSON(w, out)
}

// handleRepeated 单独给出"同名进程过多的"列表。
//
// 与 /api/now 一起做轮询：这两个数据变化快（结束进程后立刻该更新），
// 而启动项、角标那些不适合频繁全量重扫。
func (s *Server) handleRepeated(w http.ResponseWriter, r *http.Request) {
	groups, err := diag.RepeatedProcesses(6)
	if err != nil {
		writeJSON(w, []any{})
		return
	}
	writeJSON(w, groups)
}

// handleRestartExplorer 重启资源管理器。
//
// 这个操作有真实风险：早先的实现只做"杀掉再起"，在真机上把用户桌面搞没了——
// 进程起来了、5 秒后自己走了，而接口返回了成功。现在 diag.RestartExplorer
// 内部会逐步验证并且有兜底路径，这里只负责把过程如实转达给界面。
func (s *Server) handleRestartExplorer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	res, err := diag.RestartExplorer()
	if err != nil {
		// 把每一步的成败一并带上：用户需要知道工具试过什么、为什么没成。
		writeJSONCode(w, http.StatusInternalServerError, map[string]any{
			"error":    err.Error(),
			"attempts": res.Attempts,
		})
		return
	}
	now, _ := diag.SampleExplorerLight()
	writeJSON(w, map[string]any{
		"ok":       true,
		"method":   res.Method,
		"oldPid":   res.OldPID,
		"newPid":   res.NewPID,
		"attempts": res.Attempts,
		"now":      now,
		// 说明重启后的头十几秒负载偏高是正常的，免得用户以为没修好。
		"note": "刚重启的十几秒内负载偏高属正常（重建桌面与加载图标）；20 秒后的读数才是基线。",
	})
}

// revealRequest 请求在资源管理器里定位一个路径。
type revealRequest struct {
	// Path 是要定位的文件或目录。
	Path string `json:"path"`
	// Kind 决定行为：file 打开所在目录并选中该项，dir 直接打开目录。
	Kind string `json:"kind"`
}

// cleanCandidate 是一条"建议清理"的叠加处理器。
type cleanCandidate struct {
	Name   string `json:"name"`
	Vendor string `json:"vendor"`
	Reason string `json:"reason"`
}

// handleCleanCandidates 找出可以安全清理的图标叠加处理器。
//
// 两类判据：
//   - 残留：CLSID 查不到或 DLL 文件已不在 —— 永远画不出角标，白占名额
//   - 主人没在运行：DLL 在、但对应软件没开 —— 加载了也在等一个不存在的进程
//
// 系统自带的永不列入。判断放在服务端而不是前端：规则只有一份，
// 前端改不了它，也就不会出现"界面说可以清、实际清错了"的情况。
func (s *Server) handleCleanCandidates(w http.ResponseWriter, r *http.Request) {
	items, err := overlays.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var out []cleanCandidate
	for _, it := range items {
		if !it.Enabled || it.Builtin {
			continue
		}
		switch {
		case it.Dead:
			out = append(out, cleanCandidate{
				Name:   it.Name,
				Vendor: it.Vendor,
				Reason: "注册已失效（CLSID 或 DLL 不存在），永远画不出角标",
			})
		case !overlays.HasOwnerRunning(it.DLL):
			out = append(out, cleanCandidate{
				Name:   it.Name,
				Vendor: it.Vendor,
				Reason: "对应软件没在运行，加载了也在空等",
			})
		}
	}
	writeJSON(w, map[string]any{"candidates": out, "count": len(out)})
}

// handleReveal 在资源管理器里打开某个文件或目录的位置。
//
// 存在的意义：启动项列表里给的是命令字符串，用户看到 "Nexu.exe --foo"
// 没法知道它在哪、要不要留。能一键跳过去看一眼，比读路径快得多。
func (s *Server) handleReveal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req revealRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusBadRequest, "缺少路径")
		return
	}

	var err error
	if req.Kind == "dir" {
		err = shell.OpenDir(req.Path)
	} else {
		err = shell.RevealFile(req.Path)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// netdiagRequest 控制网络诊断的范围。
type netdiagRequest struct {
	// Proxy 指定代理地址，留空则自动探测。
	Proxy string `json:"proxy"`
	// SkipSchannel 跳过吊销对比（那项最慢）。
	SkipSchannel bool `json:"skipSchannel"`
}

// handleNetDiag 跑一次网络诊断。
//
// 单次诊断要十几秒，这里给一个硬上限：网络很差时各项会各自超时，
// 累加起来可能很久，没有上限浏览器会一直转圈。
func (s *Server) handleNetDiag(w http.ResponseWriter, r *http.Request) {
	opts := netdiag.Options{}
	if r.Method == http.MethodPost {
		var req netdiagRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err == nil {
			opts.Proxy = strings.TrimSpace(req.Proxy)
			opts.SkipSchannel = req.SkipSchannel
		}
	}

	// 总预算比单项超时宽，但仍有顶：最坏情况也要在合理时间内回话
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	rep, err := netdiag.Run(ctx, opts)
	if err != nil {
		// 超时也要给回话，不能让界面干等
		writeErr(w, http.StatusGatewayTimeout, "诊断超时或失败："+err.Error())
		return
	}
	writeJSON(w, rep)
}

// ---------- 节点批量筛选 ----------

// handleNodes 列出可测的策略组与节点。
func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	cli := nodescan.NewClient("")
	groups, err := cli.Groups(ctx)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	// 默认组的节点列表也一并给出，省得前端再请求一次
	group := r.URL.Query().Get("group")
	nodes, chosen, err := cli.Nodes(ctx, group)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	writeJSON(w, map[string]any{
		"groups": groups,
		"group":  chosen,
		"nodes":  nodes,
		"count":  len(nodes),
	})
}

// nodeScanRequest 是启动扫描的请求。
type nodeScanRequest struct {
	Group  string `json:"group"`
	Filter string `json:"filter"`
	Limit  int    `json:"limit"`
	Port   int    `json:"port"`
	Scheme string `json:"scheme"`
}

// handleNodeScan 启动批量扫描（立即返回，进度靠轮询）。
func (s *Server) handleNodeScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req nodeScanRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if req.Limit < 0 || req.Limit > 500 {
		writeErr(w, http.StatusBadRequest, "limit 需在 0-500 之间")
		return
	}

	err := s.nodeScan.Scan(nodescan.Options{
		Group:       req.Group,
		Filter:      strings.TrimSpace(req.Filter),
		Limit:       req.Limit,
		ProxyPort:   req.Port,
		ProxyScheme: req.Scheme,
	})
	if err != nil {
		// "已有一个扫描在进行中" 属于正常冲突，用 409 让前端好区分
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleNodeProgress 返回扫描进度供轮询。
func (s *Server) handleNodeProgress(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.nodeScan.Progress())
}

// nodeSelectRequest 是手动切换节点的请求。
type nodeSelectRequest struct {
	Group string `json:"group"`
	Node  string `json:"node"`
}

// handleNodeSelect 把一个组切到指定节点（用户点「用这个」时调）。
func (s *Server) handleNodeSelect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req nodeSelectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if strings.TrimSpace(req.Node) == "" {
		writeErr(w, http.StatusBadRequest, "缺少节点名")
		return
	}

	// 扫描期间不允许手动切 —— 会跟扫描的自动切换打架
	if s.nodeScan.Running() {
		writeErr(w, http.StatusConflict, "正在扫描中，请等它跑完再切换")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	cli := nodescan.NewClient("")
	group := req.Group
	if group == "" {
		// 没指定组时，自动挑一个含该节点的组
		_, chosen, err := cli.Nodes(ctx, "")
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		group = chosen
	}
	if err := cli.Select(ctx, group, req.Node); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "group": group, "node": req.Node})
}

// runToolRequest 请求运行一个工具脚本。
type runToolRequest struct {
	// Path 是要执行的文件的绝对路径。
	Path string `json:"path"`
}

// handleTools 列出 SystemTools 目录里的工具。
//
// 这个接口存在的意义：让界面成为所有系统工具的"总入口"，
// 用户不用再记哪个脚本放在哪、是干什么的。
func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	res := tools.List("")
	writeJSON(w, res)
}

// handleToolRun 运行一个工具脚本。
//
// 安全边界有两条，都在 shell.RunFile 里落实：
//   - 路径必须落在 SystemTools 目录下（防止界面被诱导执行任意程序）
//   - 只放行 bat/cmd/ps1/reg/exe
//
// 运行本身是异步的——脚本会自己开窗口，接口不等它跑完。
func (s *Server) handleToolRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req runToolRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusBadRequest, "缺少路径")
		return
	}

	// 只允许跑归集目录里的东西。工具目录本身是唯一的信任根。
	roots := []string{}
	if root := tools.DefaultRoot(); root != "" {
		roots = append(roots, root)
	}
	if len(roots) == 0 {
		writeErr(w, http.StatusInternalServerError, "无法确定工具目录，已拒绝执行")
		return
	}

	if err := shell.RunFile(req.Path, roots); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok":   true,
		"path": req.Path,
		// 提醒用户脚本是在新窗口里跑的，不是这个界面里。
		"note": "已交给系统执行，请留意新打开的窗口。",
	})
}

// handleKill 结束一组同名进程。
//
// 这是"卡死的进程拖累 shell"这类问题的直接解法：实测中一次 Explorer 卡顿
// 就是 23 个没有窗口的 SnippingTool 造成的，杀掉即可，无需重启。
func (s *Server) handleKill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req killRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体无法解析")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "缺少进程名")
		return
	}
	// 挡住误伤：系统关键进程不允许通过界面结束。
	if diag.IsProtected(req.Name) {
		writeErr(w, http.StatusBadRequest, "该系统进程不允许结束")
		return
	}

	n, err := diag.KillByName(req.Name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{"killed": n, "name": req.Name})
}

func (s *Server) handleElevate(w http.ResponseWriter, r *http.Request) {
	if elevate.IsAdmin() {
		writeJSON(w, map[string]any{"already": true})
		return
	}
	writeJSON(w, map[string]any{"already": false})
	// 先回响应再自我重启，否则界面拿不到确认。
	go func() {
		time.Sleep(150 * time.Millisecond)
		if err := elevate.Relaunch("gui"); err == nil {
			s.Shutdown()
		}
	}()
}

func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": true})
	go func() {
		time.Sleep(120 * time.Millisecond)
		s.Shutdown()
	}()
}

// ---------- 输出辅助 ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	// 路径里会有中文，不要转成 \uXXXX。
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]string{"error": msg})
}

// writeJSONCode 与 writeJSON 相同，但指定状态码。
func writeJSONCode(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// NormalizeAddr 把用户给的 --addr 收拢到回环地址。
//
// 这个服务能改动系统配置，暴露到局域网等于把机器交出去，
// 因此直接拒绝而不是警告放行。
func NormalizeAddr(addr string) (string, error) {
	if addr == "" {
		return "", nil
	}
	host := addr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		host = addr[:i]
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return addr, nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("只允许监听回环地址，收到 %q", addr)
	}
	return addr, nil
}
