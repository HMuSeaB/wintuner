// Package netdiag 做网络可用性诊断，结果以结构化数据返回给界面。
//
// 解决的具体问题：本机 curl.exe 走 Windows Schannel，默认强制检查证书吊销
// （CRL/OCSP）。吊销服务器连不上时会直接拒绝建连并返回 000 —— 看着像
// "网络不通"，实际是吊销检查失败。这个包把「默认」与「--ssl-no-revoke」
// 并排跑一遍，一眼就能分辨。
//
// 与 SystemTools\网络诊断.ps1 的关系：那是命令行版（双击跑，输出到窗口）。
// 这里是同一套检测放进界面，好处是不用看黑窗口、能并发跑、结果可复读。
// 两边的检测项保持一致，改一边时记得看另一边。
package netdiag

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ---------- 数据形状 ----------

// Level 是单项检测的判定级别。
type Level string

const (
	LevelOK   Level = "ok"
	LevelWarn Level = "warn"
	LevelFail Level = "fail"
	LevelInfo Level = "info"
)

// Check 是一项检测的结果。
type Check struct {
	// Key 是稳定标识，前端用来定位（如 "schannel"）。
	Key string `json:"key"`
	// Title 是给人看的标题。
	Title string `json:"title"`
	// Level 是判定结果。
	Level Level `json:"level"`
	// Headline 是一句话结论。
	Headline string `json:"headline"`
	// Detail 是补充说明（可为空）。
	Detail string `json:"detail,omitempty"`
	// Rows 是表格化的明细（如"目标 / 默认 / 跳过吊销"）。
	Rows []Row `json:"rows,omitempty"`
	// Columns 是 Rows 的表头。
	Columns []string `json:"columns,omitempty"`
	// Elapsed 是这一项花了多久（秒）。
	Elapsed float64 `json:"elapsed"`
}

// Row 是检测结果里的一行明细。
type Row struct {
	Cells  []string `json:"cells"`
	Level  Level    `json:"level,omitempty"`
	Note   string   `json:"note,omitempty"`
}

// Report 是一次完整诊断的结果。
type Report struct {
	// GeneratedAt 是生成时间（本地时区，RFC3339）。
	GeneratedAt string `json:"generatedAt"`
	// Proxy 是本次实际使用的代理地址。
	Proxy string `json:"proxy"`
	// ProxyCandidates 是探测到的可用端口。
	ProxyCandidates []string `json:"proxyCandidates"`
	// Checks 是各检测项，顺序固定。
	Checks []Check `json:"checks"`
	// Summary 是一句话总评。
	Summary string `json:"summary"`
	// Warnings 收集环境层面的问题（如端口没在听）。
	Warnings []string `json:"warnings,omitempty"`
}

// Options 控制诊断范围。
type Options struct {
	// Proxy 指定代理地址（如 http://127.0.0.1:7890）。留空则自动探测。
	Proxy string
	// SkipSchannel 跳过吊销对比（那一项耗时最长）。
	SkipSchannel bool
	// Timeout 是单项超时，默认 12 秒。
	Timeout time.Duration
	// ProxyPorts 是候选代理端口，留空用 7889/7890/7891。
	ProxyPorts []int
}

func (o Options) timeout() time.Duration {
	if o.Timeout <= 0 {
		return 12 * time.Second
	}
	return o.Timeout
}

func (o Options) ports() []int {
	if len(o.ProxyPorts) > 0 {
		return o.ProxyPorts
	}
	return []int{7889, 7890, 7891}
}

// ---------- curl 调用 ----------

// curlResult 是一次 curl 调用的结果。
type curlResult struct {
	Code    int     // HTTP 状态码，0 表示没拿到
	Seconds float64 // 耗时（从 -w 拿，比墙钟准）
	Body    string  // 响应正文
	Err     string  // 失败原因（已翻译成人话）
	// Stderr 是 curl 的原始输出，留作归因判断用。
	// 例：同样退出码 35，CRYPT_E_REVOCATION_OFFLINE 和
	// failed to receive handshake 是两种完全不同的故障。
	Stderr string
	// NoRevoke 记录这次调用是否带了 --ssl-no-revoke。
	// 归因时要看它：带了还失败，就不能归因于吊销检查。
	NoRevoke bool
}

// OK 表示拿到了 2xx 或 3xx（3xx 是正常重定向）。
func (r curlResult) OK() bool {
	return (r.Code >= 200 && r.Code < 400)
}

func (r curlResult) Reachable() bool {
	return r.Code >= 200 && r.Code < 500
}

// findCurl 定位 curl。
//
// 优先用 System32 下的——那是 Windows 自带的，行为最可预期。
// 找不到再看 PATH，都没有就返回空串（由调用方如实报错）。
func findCurl() string {
	if runtime.GOOS == "windows" {
		if root := os.Getenv("SystemRoot"); root != "" {
			p := root + `\System32\curl.exe`
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	if p, err := exec.LookPath("curl"); err == nil {
		return p
	}
	return ""
}

// errLinePattern 从 curl 的 stderr 里挑出真正有信息量的那行。
//
// curl -v 的输出里大部分是连接过程，只有几行是错误。挑最有价值的一条，
// 避免把整个 stderr 塞给界面。
var errLinePattern = regexp.MustCompile(`(?i)(CRYPT_E\w+|schannel:[^|]*|curl: \(\d+\)[^|]*|SSL|handshake|resolve|refused|timed out|Failed to connect)`)

// runCurl 执行一次 curl，返回状态码与正文。
//
// 关于两个 -o/-w 的用法：正文写进临时文件、stdout 只留 -w 的格式化串。
// 这样 PowerShell 那套"stderr 混进结果""按控制台宽度截断"的问题
// 在 Go 这边根本不会出现——exec 把三个流分得很清楚。
func runCurl(ctx context.Context, url string, opts curlOpts) curlResult {
	curl := findCurl()
	if curl == "" {
		return curlResult{Err: "找不到 curl.exe"}
	}

	args := []string{"-s", "-o", "-", "-w", "\n__META__%{http_code} %{time_total}"}
	if opts.noRevoke {
		args = append(args, "--ssl-no-revoke")
	}
	if opts.follow {
		args = append(args, "-L")
	}
	if opts.header != "" {
		args = append(args, "-H", opts.header)
	}
	args = append(args, "-m", fmt.Sprintf("%d", int(opts.timeout.Seconds())))
	if opts.proxy != "" {
		args = append(args, "-x", opts.proxy)
	} else {
		args = append(args, "--noproxy", "*")
	}
	args = append(args, url)

	cmd := exec.CommandContext(ctx, curl, args...)
	hideWindow(cmd)

	// 必须显式接住 stderr：cmd.Output() 只在 ExitError.Stderr 里给内容，
	// 而那个字段只有在 Cmd.Stderr 为空时才会被填充——实测拿不到，
	// 导致"失败原因"全是"无输出"。显式挂一个 buffer 最可靠。
	var stderrBuf strings.Builder

	// curl 的进度表头在 stderr，正文在 stdout。这里只关心正文，
	// 所以 stdout 全收、stderr 也全收（正文会被 -w 的标记切开）。
	var stdoutBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	stderr := stderrBuf.String()

	text := stdoutBuf.String()
	res := curlResult{NoRevoke: opts.noRevoke}

	// 从尾部剥出 __META__ 行
	if i := strings.LastIndex(text, "\n__META__"); i >= 0 {
		res.Body = text[:i]
		meta := strings.TrimSpace(text[i+len("\n__META__"):])
		var code int
		var secs float64
		if _, e := fmt.Sscanf(meta, "%d %f", &code, &secs); e == nil {
			res.Code = code
			res.Seconds = secs
		}
	} else {
		res.Body = text
	}

	if res.Code == 0 {
		// ctx 超时导致的 kill 会在 stderr 里留下 "signal: killed"，
		// 那对用户没意义——直接说"超时"更好懂。
		deadline := ctx.Err() != nil
		if deadline || strings.Contains(stderr, "signal: killed") ||
			strings.Contains(stderr, "context canceled") {
			res.Err = "超时（" + fmt.Sprintf("%.0f", opts.timeout.Seconds()) + " 秒无响应）"
		} else if t := readableErr(err, stderr); t != "" && !strings.HasPrefix(t, "curl 退出码") {
			// 优先用按证据翻译出来的说法 —— 它比 curl 那句半截话准确
			res.Err = t
		} else {
			// 翻译不出具体原因时，退回 curl 自己的原文
			res.Err = pickErrLine(stderr)
		}
		// 原文留着，供归因判断（如"是否真是吊销问题"）用
		res.Stderr = stderr
	}
	return res
}

type curlOpts struct {
	proxy    string
	noRevoke bool
	follow   bool
	header   string
	timeout  time.Duration
}

// curlExitText 把 curl 的退出码翻译成人话。
//
// ★ 退出码 35 是个陷阱：它同时覆盖两种完全不同的故障，光看码分不出来。
//
//	CRYPT_E_REVOCATION_OFFLINE  → 本机证书吊销检查失败（加 --ssl-no-revoke 可解）
//	failed to receive handshake → 隧道通了但对端没回 TLS 握手（节点/代理的问题）
//
// 所以这里必须结合 stderr 原文判断，不能只看码。stderr 为空时才退回按码翻译。
func curlExitText(code int, stderr string) string {
	low := strings.ToLower(stderr)

	// 先按 stderr 里的具体证据判，这比退出码精确得多
	switch {
	case strings.Contains(stderr, "CRYPT_E_REVOCATION_OFFLINE"):
		return "证书吊销检查失败（加 --ssl-no-revoke 可绕过）"
	case strings.Contains(low, "failed to receive handshake"):
		return "TLS 握手无响应 —— 隧道通了但对端没回握手，通常是节点/代理转发有问题"
	case strings.Contains(low, "certificate has expired"):
		return "服务端证书已过期"
	case strings.Contains(low, "self signed certificate"),
		strings.Contains(low, "unable to get local issuer"):
		return "证书链不被信任"
	case strings.Contains(low, "empty reply from server"):
		return "服务器返回空响应（连接被对端中断）"
	case strings.Contains(low, "connection reset"):
		return "连接被重置"
	case strings.Contains(low, "could not resolve host"),
		strings.Contains(low, "name or service not known"):
		return "无法解析主机名（DNS 失败）"
	case strings.Contains(low, "failed to connect"),
		strings.Contains(low, "connection refused"):
		return "连不上目标（连接被拒）"
	case strings.Contains(low, "operation timed out"),
		strings.Contains(low, "timeout was reached"):
		return "超时"
	}

	// stderr 没给出线索时，只能按退出码说个大概
	switch code {
	case 6:
		return "无法解析主机名（DNS 失败）"
	case 7:
		return "连不上目标（连接被拒）"
	case 28:
		return "超时"
	case 35:
		// 走到这里说明 stderr 里没有可辨识的证据。
		// 不要再断言"就是吊销问题"——那正是把两种故障混为一谈的老毛病。
		return "SSL/TLS 握手失败（原因未明，可试 --ssl-no-revoke 排除吊销检查）"
	case 51, 58, 59, 60:
		return "证书校验失败"
	case 52:
		return "服务器返回了空响应"
	case 56:
		return "接收数据时断开"
	}
	return fmt.Sprintf("curl 退出码 %d", code)
}

// readableErr 把 exec 的错误翻成人话。
//
// exec 给的是 "exit status 35" 这种。curl 自己那句（curl: (35) xxx）
// 信息更全，但往往被截断；所以这里优先用 stderr 里的具体证据来判。
func readableErr(err error, stderr string) string {
	if err == nil {
		return ""
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return curlExitText(ee.ExitCode(), stderr)
	}
	if s := curlExitText(0, stderr); !strings.HasPrefix(s, "curl 退出码") {
		return s
	}
	return err.Error()
}

// pickErrLine 从 stderr 里挑一条最有价值的错误说明。
func pickErrLine(stderr string) string {
	if stderr == "" {
		return "无输出"
	}
	best := ""
	for _, line := range strings.Split(stderr, "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.Contains(l, "--:--:--") {
			continue
		}
		if strings.HasPrefix(l, "curl: (") {
			return l // curl 自己那句最完整
		}
		if errLinePattern.MatchString(l) {
			clean := strings.TrimPrefix(l, "* ")
			// 取消不是错误，是超时
			if strings.Contains(clean, "context canceled") || strings.Contains(clean, "signal: killed") {
				return "超时"
			}
			// CRYPT_E 那条信息量最大，直接用
			if strings.Contains(clean, "CRYPT_E") {
				return clean
			}
			if best == "" {
				best = clean
			}
		}
	}
	if best != "" {
		return best
	}
	return strings.TrimSpace(strings.Split(stderr, "\n")[0])
}

// ---------- 代理端口探测 ----------

// probePorts 找出哪些端口在监听，返回 (监听中的端口, 可用作代理的地址)。
//
// 分两步：先看端口有没有在听（便宜），再逐个试能否真的走通（贵）。
// 只对着"在听"的试，能省掉几个必然超时的调用。
func probePorts(ctx context.Context, ports []int, timeout time.Duration) (listening []int, usable string) {
	for _, p := range ports {
		if portListening(p) {
			listening = append(listening, p)
		}
	}
	for _, p := range listening {
		for _, scheme := range []string{"http", "socks5h"} {
			addr := fmt.Sprintf("%s://127.0.0.1:%d", scheme, p)
			cctx, cancel := context.WithTimeout(ctx, timeout)
			r := runCurl(cctx, "https://api.ipify.org", curlOpts{
				proxy: addr, noRevoke: true, timeout: timeout,
			})
			cancel()
			if r.Code == 200 {
				return listening, addr
			}
		}
	}
	return listening, ""
}

// portListening 判断本地某端口是否有监听。
func portListening(port int) bool {
	ln, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 400*time.Millisecond)
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// ---------- 各检测项 ----------

// schannelTargets 是吊销对比用的目标。
//
// 选这三个：GitHub 的 API 与 raw 是两个不同的证书链，Google 用来确认
// "跳过后仍不通"是代理问题而非吊销问题。
var schannelTargets = []struct{ name, url string }{
	{"api.github.com", "https://api.github.com"},
	{"raw.githubusercontent.com", "https://raw.githubusercontent.com"},
	{"www.google.com", "https://www.google.com"},
}

// checkSchannel 并排跑"默认"与"跳过吊销"，判断是否吊销检查问题。
func checkSchannel(ctx context.Context, timeout time.Duration) Check {
	start := time.Now()
	c := Check{
		Key:     "schannel",
		Title:   "Schannel 证书吊销检查",
		Columns: []string{"目标", "默认", "跳过吊销", "耗时"},
	}

	type pair struct{ a, b curlResult }
	results := make([]pair, len(schannelTargets))
	var wg sync.WaitGroup
	for i, t := range schannelTargets {
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			// 两个请求也并发：对比项本身不互相依赖
			var inner sync.WaitGroup
			inner.Add(2)
			go func() {
				defer inner.Done()
				results[i].a = runCurl(ctx, url, curlOpts{timeout: timeout})
			}()
			go func() {
				defer inner.Done()
				results[i].b = runCurl(ctx, url, curlOpts{noRevoke: true, timeout: timeout})
			}()
			inner.Wait()
		}(i, t.url)
	}
	wg.Wait()

	revokeSuspect := false
	// revokeConfirmed 是"有直接证据"的那种——stderr 里明确报了 CRYPT_E。
	// 只有它才配得上界面上那句"确认是吊销检查问题"。
	revokeConfirmed := false
	firstErr := ""
	for i, t := range schannelTargets {
		a, b := results[i].a, results[i].b
		cells := []string{t.name, codeText(a), codeText(b),
			fmt.Sprintf("%.1fs", a.Seconds+b.Seconds)}

		row := Row{Cells: cells}
		switch {
		case a.OK():
			row.Level = LevelOK
		case b.OK():
			// 默认失败、跳过成功 → 高度怀疑是吊销问题。
			// 但再看一眼 stderr：有 CRYPT_E 证据才算"确认"，
			// 否则只能说"表现符合"，可能是抖动。
			row.Level = LevelFail
			revokeSuspect = true
			if isRevokeFailure(a) {
				revokeConfirmed = true
			}
			row.Note = "默认不通、跳过吊销可通"
			if firstErr == "" {
				firstErr = a.Err
			}
		default:
			row.Level = LevelWarn
			if isHandshakeStall(a) && isHandshakeStall(b) {
				row.Note = "两者都卡在 TLS 握手（节点转发问题，与证书无关）"
			} else {
				row.Note = "两者都不通（可能是代理或目标本身的问题）"
			}
		}
		c.Rows = append(c.Rows, row)
	}

	switch {
	case revokeConfirmed:
		c.Level = LevelFail
		c.Headline = "确认是证书吊销检查问题"
		c.Detail = "「默认」拿不到响应，加 --ssl-no-revoke 就能通，" +
			"且 curl 明确报了 CRYPT_E_REVOCATION_OFFLINE。"
		if firstErr != "" {
			c.Detail += "\ncurl 报告：" + firstErr
		}
		c.Detail += "\n\n" +
			"影响范围：只有 curl.exe。git 不受影响（你的 .gitconfig 里已有 " +
			"schannelCheckRevoke = false），PowerShell 的 Invoke-WebRequest 也不受影响。\n" +
			"临时对策：curl 加 --ssl-no-revoke。"
	case revokeSuspect:
		c.Level = LevelWarn
		c.Headline = "疑似吊销检查问题（但未见直接证据）"
		c.Detail = "同一目标「默认」不通、「跳过吊销」通过 —— 符合吊销检查失败的表现，" +
			"但 curl 没报出 CRYPT_E，也可能是网络抖动。建议再测一次确认。"
		if firstErr != "" {
			c.Detail += "\n默认那次报告：" + firstErr
		}
	default:
		// 全都通过，或全都不通
		allOK := true
		for _, r := range c.Rows {
			if r.Level != LevelOK {
				allOK = false
				break
			}
		}
		if allOK {
			c.Level = LevelOK
			c.Headline = "未发现吊销检查问题"
			c.Detail = "两列结果一致，说明证书链正常。"
		} else {
			c.Level = LevelWarn
			c.Headline = "部分目标不通，但不是吊销问题"
			c.Detail = "两列结果一致 —— 默认与跳过吊销都拿不到响应，" +
				"问题在代理或目标可达性，不在证书。"
		}
	}

	c.Elapsed = time.Since(start).Seconds()
	return c
}

// checkEgress 查出口 IP 与归属。
func checkEgress(ctx context.Context, proxy string, timeout time.Duration) Check {
	start := time.Now()
	c := Check{
		Key:   "egress",
		Title: "出口 IP 与归属",
	}

	r := runCurl(ctx, "https://api.ipify.org", curlOpts{
		proxy: proxy, noRevoke: true, timeout: timeout,
	})
	ip := strings.TrimSpace(r.Body)
	if !ipv4Re.MatchString(ip) {
		c.Level = LevelFail
		c.Headline = "取出口 IP 失败"
		c.Detail = summarizeErr(r)
		c.Elapsed = time.Since(start).Seconds()
		return c
	}

	c.Level = LevelInfo
	c.Headline = "出口 IP：" + ip
	c.Elapsed = time.Since(start).Seconds()

	// 归属：ip-api 信息全但只有 HTTP；失败退回 ipwho.is
	if info, rows, ok := lookupGeo(ctx, proxy, ip, timeout); ok {
		c.Detail = info
		c.Rows = rows
	} else {
		c.Detail = "归属查询失败（两个端点都没返回有效数据）"
	}
	c.Elapsed = time.Since(start).Seconds()
	return c
}

var ipv4Re = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$`)

// lookupGeo 查 IP 归属，返回一句概述 + 明细行。
func lookupGeo(ctx context.Context, proxy, ip string, timeout time.Duration) (string, []Row, bool) {
	// 端点一：ip-api.com（信息全，需 HTTP）
	r := runCurl(ctx, "http://ip-api.com/json/"+ip+
		"?fields=status,country,countryCode,city,isp,as,proxy,hosting,mobile",
		curlOpts{proxy: proxy, noRevoke: true, timeout: timeout})
	if r.Code == 200 {
		var v struct {
			Status  string `json:"status"`
			Country string `json:"country"`
			City    string `json:"city"`
			ISP     string `json:"isp"`
			AS      string `json:"as"`
			Proxy   bool   `json:"proxy"`
			Hosting bool   `json:"hosting"`
			Mobile  bool   `json:"mobile"`
		}
		if json.Unmarshal([]byte(r.Body), &v) == nil && v.Status == "success" {
			kind := classifyIP(v.Proxy, v.Hosting, v.Mobile)
			rows := []Row{
				{Cells: []string{"归属", strings.TrimSpace(v.Country + " / " + v.City)}},
				{Cells: []string{"ASN", v.AS}},
				{Cells: []string{"ISP", v.ISP}},
				{Cells: []string{"类型", kind}},
			}
			return fmt.Sprintf("%s / %s　%s　判定为：%s", v.Country, v.City, v.AS, kind), rows, true
		}
	}

	// 端点二：ipwho.is（HTTPS，走代理更稳）
	r2 := runCurl(ctx, "https://ipwho.is/"+ip, curlOpts{
		proxy: proxy, noRevoke: true, timeout: timeout,
	})
	if r2.Code == 200 {
		var v struct {
			Success    bool   `json:"success"`
			Country    string `json:"country"`
			City       string `json:"city"`
			Connection struct {
				ASN int    `json:"asn"`
				ISP string `json:"isp"`
			} `json:"connection"`
			Security struct {
				Proxy   bool `json:"proxy"`
				Hosting bool `json:"hosting"`
			} `json:"security"`
		}
		if json.Unmarshal([]byte(r2.Body), &v) == nil && v.Success && v.Country != "" {
			kind := classifyIP(v.Security.Proxy, v.Security.Hosting, false)
			asn := fmt.Sprintf("AS%d %s", v.Connection.ASN, v.Connection.ISP)
			rows := []Row{
				{Cells: []string{"归属", strings.TrimSpace(v.Country + " / " + v.City)}},
				{Cells: []string{"ASN", asn}},
				{Cells: []string{"类型", kind}},
			}
			return fmt.Sprintf("%s / %s　%s　判定为：%s", v.Country, v.City, asn, kind), rows, true
		}
	}
	return "", nil, false
}

// classifyIP 把三个标记翻成一句人话。
func classifyIP(proxy, hosting, mobile bool) string {
	var parts []string
	if proxy {
		parts = append(parts, "代理")
	}
	if hosting {
		parts = append(parts, "机房")
	}
	if mobile {
		parts = append(parts, "移动网络")
	}
	if len(parts) == 0 {
		return "住宅 / 干净"
	}
	return strings.Join(parts, " + ")
}

// checkNCR 用 Google 的 no-country-redirect 端点判定地区归属。
//
// 这是"Gemini 能不能用"的关键探针：第三方 GeoIP 说美国不算数，
// 得看 Google 自己怎么判。落到 .hk 就是被判为香港/中国。
func checkNCR(ctx context.Context, proxy string, timeout time.Duration) Check {
	start := time.Now()
	c := Check{
		Key:   "ncr",
		Title: "Google 地区判定（ncr 探针）",
	}

	// 要 -L 跟随重定向，且用 %{url_effective} 拿最终落点。
	// 这里不需要正文，所以单独走一次带 WriteOut 的调用。
	eff := runCurlEffective(ctx, "https://www.google.com/ncr", proxy, timeout)
	c.Elapsed = time.Since(start).Seconds()

	if eff == "" {
		c.Level = LevelFail
		c.Headline = "ncr 探针无返回"
		c.Detail = "代理不通或超时"
		return c
	}

	switch {
	case strings.Contains(eff, "google.com.hk"):
		c.Level = LevelFail
		c.Headline = "落点 google.com.hk —— Google 判你为香港/中国"
		c.Detail = "Gemini 网页版会被地区门拦住，换节点无效（这是 IP 归属问题）。"
	case regexp.MustCompile(`google\.(cn|ru|ir)`).MatchString(eff):
		c.Level = LevelFail
		c.Headline = "落点 " + eff + " —— 受限地区"
	case regexp.MustCompile(`google\.com/?$`).MatchString(eff) ||
		strings.HasSuffix(eff, "/ncr"):
		c.Level = LevelOK
		c.Headline = "落点 google.com —— Google 判你在美区"
		c.Detail = "Gemini 可用（网页版能否打开还取决于浏览器侧的 Cookie 与语言设置）。"
	default:
		c.Level = LevelWarn
		c.Headline = "落点 " + eff
		c.Detail = "不是美区，可能影响 Gemini。"
	}
	return c
}

// runCurlEffective 取跟随重定向后的最终 URL。
func runCurlEffective(ctx context.Context, url, proxy string, timeout time.Duration) string {
	curl := findCurl()
	if curl == "" {
		return ""
	}
	args := []string{"-s", "-L", "-o", os.DevNull, "-w", "%{url_effective}",
		"--ssl-no-revoke", "-m", fmt.Sprintf("%d", int(timeout.Seconds()))}
	if proxy != "" {
		args = append(args, "-x", proxy)
	} else {
		args = append(args, "--noproxy", "*")
	}
	args = append(args, url)

	cmd := exec.CommandContext(ctx, curl, args...)
	hideWindow(cmd)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

// siteTargets 是连通性检测的目标。
var siteTargets = []struct{ name, url string }{
	{"GitHub", "https://github.com"},
	{"GitHub API", "https://api.github.com"},
	{"Google", "https://www.google.com"},
	{"GLaDOS", "https://glados.cloud"},
	{"Telegram", "https://api.telegram.org"},
}

// checkSites 并发检测常用站点连通性。
//
// 站点之间互相独立，并发跑能把总耗时压到"最慢那一个"。
// 实测串行要 30 秒以上，并发后 12 秒左右（受超时值限制）。
func checkSites(ctx context.Context, proxy string, timeout time.Duration) Check {
	start := time.Now()
	c := Check{
		Key:     "sites",
		Title:   "常用站点连通性（经代理）",
		Columns: []string{"站点", "HTTP", "耗时"},
	}

	results := make([]curlResult, len(siteTargets))
	var wg sync.WaitGroup
	for i, t := range siteTargets {
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			results[i] = runCurl(ctx, url, curlOpts{
				proxy: proxy, noRevoke: true, timeout: timeout,
			})
		}(i, t.url)
	}
	wg.Wait()

	fails := 0
	for i, t := range siteTargets {
		r := results[i]
		row := Row{Cells: []string{t.name, codeText(r), fmt.Sprintf("%.2fs", r.Seconds)}}
		if r.Reachable() {
			row.Level = LevelOK
		} else {
			row.Level = LevelFail
			row.Note = summarizErrShort(r)
			fails++
		}
		c.Rows = append(c.Rows, row)
	}

	c.Elapsed = time.Since(start).Seconds()
	if fails == 0 {
		c.Level = LevelOK
		c.Headline = fmt.Sprintf("%d 个站点全部可达", len(siteTargets))
	} else {
		c.Level = LevelWarn
		c.Headline = fmt.Sprintf("%d 个站点里有 %d 个不通", len(siteTargets), fails)
		c.Detail = "不通的那些看「备注」列。这类失败常常是节点在抖——" +
			"同一个节点不同时刻结果可能不一样，建议过一会儿再测一次。"
	}
	return c
}

// isRevokeFailure 判断这次失败是否由证书吊销检查引起。
//
// 判据是 stderr 里的 CRYPT_E_REVOCATION_OFFLINE —— 这是唯一的直接证据。
// 不能只看退出码：35 同时覆盖"吊销检查失败"和"对端没回 TLS 握手"
// 两种完全不同的故障（实测确认）。
func isRevokeFailure(r curlResult) bool {
	return strings.Contains(r.Stderr, "CRYPT_E_REVOCATION_OFFLINE")
}

// isHandshakeStall 判断是否是"隧道通了但对端没回握手"。
//
// 这跟吊销检查无关，是节点/代理转发层面的问题：
// 实测 stderr 里是 "failed to receive handshake"，而 CONNECT 隧道是 200。
func isHandshakeStall(r curlResult) bool {
	return strings.Contains(strings.ToLower(r.Stderr), "failed to receive handshake")
}

// summarizErrShort 给表格里的备注列用，控制在很短。
//
// ★ 归因要按证据来，别按退出码猜：
//   - stderr 含 CRYPT_E_REVOCATION_OFFLINE → 才是吊销检查问题
//   - 但若这次已加 --ssl-no-revoke 还出这个 → 说明加参数没生效，另说
//   - failed to receive handshake → 节点问题，跟证书无关
//
// 早先的版本把所有"含 CRYPT_E 字样"的错都归成吊销问题，
// 于是站点连通性（已加 --ssl-no-revoke）的失败被误报成"吊销检查失败"，
// 会让人以为加个参数就能解决 —— 错的引导比不说更糟。
func summarizErrShort(r curlResult) string {
	if isHandshakeStall(r) {
		return "TLS 握手无响应（节点转发问题，与证书无关）"
	}
	if isRevokeFailure(r) {
		if r.NoRevoke {
			return "吊销检查仍然失败（已加 --ssl-no-revoke，可能参数未生效）"
		}
		return "证书吊销检查失败（CRYPT_E）"
	}
	e := r.Err
	if e == "" {
		return "无响应"
	}
	// 已经加了 --ssl-no-revoke 却仍失败时，"可试 --ssl-no-revoke" 这句
	// 读起来自相矛盾；换成中性说法。
	if r.NoRevoke {
		e = strings.Replace(e, "（原因未明，可试 --ssl-no-revoke 排除吊销检查）",
			"（已绕过吊销检查，仍未通）", 1)
	}
	return truncateRunes(e, 40)
}

// truncateRunes 按「字符」而不是「字节」截断。
//
// 直接切字节会把中文和 emoji 劈成半个 UTF-8 序列，
// 显示出来就是乱码方块（实测踩过：'原因未明' 结尾变成 '未��'）。
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max-3]) + "..."
}

// verdictTargets 是交叉判定用的目标。
//
// 选 GitHub 和 Google 这两个：它们在正常情况下行为相反 ——
// GitHub 直连基本不通（国内）、Google 直连也不通但走代理应该通。
// 一旦出现"代理不通、直连却通"，就明确指向节点问题。
var verdictTargets = []struct{ name, url string }{
	{"GitHub", "https://api.github.com"},
	{"Google", "https://www.google.com"},
}

// checkVerdict 交叉比对「走代理」与「直连」，判断问题出在哪一层。
//
// 为什么需要这一项：单看某一项失败说明不了问题出在哪 ——
// 可能是本机证书、可能是代理软件、可能是节点、也可能是目标本身。
// 但把两组结果交叉起来看，指向就很明确了：
//
//	代理通 + 直连不通   → 正常（本就该走代理）
//	代理不通 + 直连通   → ★ 节点对该目标有问题（反常，最值得注意）
//	两边都不通          → 目标本身不可达，或本机网络断了
//	两边都通            → 该目标无需代理
//
// 实测案例（2026-10-04）：GitHub 代理不通(握手失败) + 直连通，
// Google 代理通 + 直连不通 —— 一眼看出是节点对 GitHub 的转发有问题。
func checkVerdict(ctx context.Context, proxy string, timeout time.Duration) Check {
	start := time.Now()
	c := Check{
		Key:     "verdict",
		Title:   "问题定位（代理 vs 直连交叉比对）",
		Columns: []string{"目标", "走代理", "直连", "指向"},
	}

	type quad struct{ viaProxy, direct curlResult }
	quads := make([]quad, len(verdictTargets))
	var wg sync.WaitGroup
	for i, t := range verdictTargets {
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			var inner sync.WaitGroup
			inner.Add(2)
			go func() {
				defer inner.Done()
				quads[i].viaProxy = runCurl(ctx, url, curlOpts{
					proxy: proxy, noRevoke: true, timeout: timeout,
				})
			}()
			go func() {
				defer inner.Done()
				quads[i].direct = runCurl(ctx, url, curlOpts{
					noRevoke: true, timeout: timeout,
				})
			}()
			inner.Wait()
		}(i, t.url)
	}
	wg.Wait()

	var nodeSuspects, unreachable []string
	for i, t := range verdictTargets {
		q := quads[i]
		pOK, dOK := q.viaProxy.OK() || q.viaProxy.Reachable(),
			q.direct.OK() || q.direct.Reachable()

		var point string
		row := Row{Cells: []string{t.name, codeText(q.viaProxy),
			codeText(q.direct), ""}}

		switch {
		case pOK && !dOK:
			point = "正常（该目标走代理）"
			row.Level = LevelOK
		case !pOK && dOK:
			point = "★ 节点对该目标有问题"
			row.Level = LevelFail
			nodeSuspects = append(nodeSuspects, t.name)
			if q.viaProxy.Err != "" {
				row.Note = "代理侧失败原因：" + summarizErrShort(q.viaProxy)
			}
		case !pOK && !dOK:
			point = "两边都不通"
			row.Level = LevelWarn
			unreachable = append(unreachable, t.name)
		default:
			point = "无需代理"
			row.Level = LevelInfo
		}
		row.Cells[3] = point
		c.Rows = append(c.Rows, row)
	}

	switch {
	case len(nodeSuspects) > 0:
		c.Level = LevelFail
		c.Headline = fmt.Sprintf("节点对 %s 有问题：走代理不通，直连反而通",
			strings.Join(nodeSuspects, "、"))
		c.Detail = "这是反常现象 —— 说明问题在节点/代理的转发，不在你本机，也不在证书。\n" +
			"换一个节点试试；若是某个特定站点长期如此，多半是那个节点的落地对它不友好。"
	case len(unreachable) > 0:
		c.Level = LevelWarn
		c.Headline = fmt.Sprintf("有 %d 个目标两边都不通",
			len(unreachable))
		c.Detail = "这些目标在当前网络下本就不可达，不代表配置有问题。"
	default:
		c.Level = LevelOK
		c.Headline = "分流正常：该走代理的都走代理了"
		c.Detail = "没有出现「代理不通但直连能通」这种反常情况。"
	}
	c.Elapsed = time.Since(start).Seconds()
	return c
}

// checkDirect 不走代理做对照。
//
// 两个目标 × 两种模式 = 4 次调用，全部并发。
func checkDirect(ctx context.Context, timeout time.Duration) Check {
	start := time.Now()
	c := Check{
		Key:     "direct",
		Title:   "直连对照（不走代理）",
		Columns: []string{"目标", "默认", "跳过吊销"},
	}

	targets := []struct{ name, url string }{
		{"GitHub API", "https://api.github.com"},
		{"Google", "https://www.google.com"},
	}

	type pair struct{ a, b curlResult }
	pairs := make([]pair, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			var inner sync.WaitGroup
			inner.Add(2)
			go func() {
				defer inner.Done()
				pairs[i].a = runCurl(ctx, url, curlOpts{timeout: timeout})
			}()
			go func() {
				defer inner.Done()
				pairs[i].b = runCurl(ctx, url, curlOpts{noRevoke: true, timeout: timeout})
			}()
			inner.Wait()
		}(i, t.url)
	}
	wg.Wait()

	for i, t := range targets {
		a, b := pairs[i].a, pairs[i].b
		row := Row{Cells: []string{t.name, codeText(a), codeText(b)}}
		switch {
		case a.OK():
			row.Level = LevelOK
		case b.OK():
			row.Level = LevelWarn
			row.Note = "需要 --ssl-no-revoke"
		default:
			row.Level = LevelFail
			row.Note = "直连不通"
		}
		c.Rows = append(c.Rows, row)
	}

	anyOK, needRevoke := false, false
	for _, r := range c.Rows {
		if r.Level == LevelOK {
			anyOK = true
		}
		if r.Level == LevelWarn {
			needRevoke = true
		}
	}
	switch {
	case needRevoke:
		c.Level = LevelWarn
		c.Headline = "直连可用，但要绕过吊销检查"
		c.Detail = "git 不受影响（.gitconfig 已设 schannelCheckRevoke=false）。"
	case anyOK:
		c.Level = LevelOK
		c.Headline = "直连可用"
	default:
		c.Level = LevelWarn
		c.Headline = "直连不通（国内网络下属正常）"
		c.Detail = "这些目标本就该走代理。"
	}
	c.Elapsed = time.Since(start).Seconds()
	return c
}

// codeText 把状态码渲染成紧凑文本。
func codeText(r curlResult) string {
	if r.Code == 0 {
		return "000"
	}
	return fmt.Sprintf("%d", r.Code)
}

// summarizeErr 生成一句可读的失败原因。
func summarizeErr(r curlResult) string {
	if r.Err != "" {
		return r.Err
	}
	return "未拿到响应"
}

// ---------- 主流程 ----------

// Run 执行完整诊断。
//
// 各项之间互相独立，所以并发跑——串行的话一轮要 30 秒以上，
// 并发后受最慢的一项限制（通常是吊销对比，约 12 秒）。
func Run(ctx context.Context, opts Options) (*Report, error) {
	timeout := opts.timeout()
	rep := &Report{
		GeneratedAt: time.Now().Format(time.RFC3339),
	}

	// 1) 找代理
	listening, usable := probePorts(ctx, opts.ports(), min(timeout, 6*time.Second))
	for _, p := range listening {
		rep.ProxyCandidates = append(rep.ProxyCandidates, fmt.Sprintf("127.0.0.1:%d", p))
	}
	proxy := opts.Proxy
	if proxy == "" {
		proxy = usable
	}
	rep.Proxy = proxy

	if len(listening) == 0 {
		rep.Warnings = append(rep.Warnings,
			"没发现 7889 / 7890 / 7891 在监听 —— 代理软件是不是没开？后面的检测会跳过。")
	} else if proxy == "" {
		rep.Warnings = append(rep.Warnings,
			"端口在监听，但没有一个能走通 —— 代理可能没连上节点。")
	}

	if proxy == "" {
		// 没代理也要给直连对照，否则界面上一片空白
		rep.Checks = append(rep.Checks, checkDirect(ctx, timeout))
		rep.Summary = "没有可用代理，只做了直连对照。"
		return rep, nil
	}

	// 2) 各项并发
	type slot struct {
		idx int
		chk Check
	}
	var tasks []func() Check
	tasks = append(tasks, func() Check { return checkEgress(ctx, proxy, timeout) })
	tasks = append(tasks, func() Check { return checkNCR(ctx, proxy, timeout) })
	tasks = append(tasks, func() Check { return checkSites(ctx, proxy, timeout) })
	if !opts.SkipSchannel {
		tasks = append(tasks, func() Check { return checkSchannel(ctx, timeout) })
	}
	tasks = append(tasks, func() Check { return checkDirect(ctx, timeout) })
	tasks = append(tasks, func() Check { return checkVerdict(ctx, proxy, timeout) })

	results := make([]Check, len(tasks))
	var wg sync.WaitGroup
	for i, fn := range tasks {
		wg.Add(1)
		go func(i int, fn func() Check) {
			defer wg.Done()
			results[i] = fn()
		}(i, fn)
	}
	wg.Wait()

	// 固定顺序：吊销对比放最前（本机最容易出问题），定位结论放最后（它是综合判断）
	order := []string{"schannel", "egress", "ncr", "sites", "direct", "verdict"}
	byKey := map[string]Check{}
	for _, c := range results {
		byKey[c.Key] = c
	}
	for _, k := range order {
		if c, ok := byKey[k]; ok {
			rep.Checks = append(rep.Checks, c)
		}
	}

	// 3) 总评
	rep.Summary = summarize(rep.Checks)
	return rep, nil
}

// summarize 把各项结果汇成一句话。
//
// 优先级：节点问题 > 其他失败 > 警告 > 全通过。
// 「节点问题」要排最前 —— 它最需要用户采取行动（换节点），
// 而其他失败很多是环境固有的、不必处理。
func summarize(checks []Check) string {
	var nodeIssue, fails, warns []string
	for _, c := range checks {
		if c.Key == "verdict" && c.Level == LevelFail {
			nodeIssue = append(nodeIssue, c.Headline)
			continue
		}
		switch c.Level {
		case LevelFail:
			fails = append(fails, c.Title)
		case LevelWarn:
			warns = append(warns, c.Title)
		}
	}
	switch {
	case len(nodeIssue) > 0:
		return nodeIssue[0]
	case len(fails) > 0:
		return fmt.Sprintf("有 %d 项失败：%s", len(fails), strings.Join(fails, "、"))
	case len(warns) > 0:
		return fmt.Sprintf("基本正常，%d 项需留意：%s", len(warns), strings.Join(warns, "、"))
	default:
		return "各项检测均正常。"
	}
}

func min(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
