// Package nodescan 批量测代理节点，筛出对特定目标真正可用的。
//
// 解决的具体问题：订阅里常有几十上百个节点，名字上的国旗/城市标注
// 不代表出口归属（实测 edgetunnel 的 "US 联通优选" 实际落在
// Cloudflare 段），而且节点质量抖动严重 —— 同一节点不同时刻
// 表现可能完全不同。所以只能逐个实测。
//
// 判定标准（按重要性排序）：
//  1. ncr 落点 —— Google 自己怎么判定你的地区。落 google.com 才算美区，
//     落 .hk 说明被判为香港/中国（Gemini 网页版会被地区门拦）。
//  2. GitHub 连通 —— 实测某些节点对 GitHub 的转发有问题（握手无响应）。
//  3. 出口 IP 归属 —— 用第三方 GeoIP 看落地，作为参考。
//
// 与 SystemTools\scan-nodes.ps1 的关系：那是命令行版（串行）。
// 这里是同一套流程放进界面，改进在于并发、以及多了 GitHub 维度。
package nodescan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultAPI 是 FlClash 的外部控制接口。
//
// 与备忘里记的一致：本机已启用，监听 127.0.0.1:9090。
const DefaultAPI = "http://127.0.0.1:9090"

// groupTypes 是"策略组"类型，不是真实节点。
//
// 除了常见的 Selector/URLTest/Fallback，还列了几个容易漏的：
// RejectDrop / PassRule / Compatible / Pass —— 实测本机订阅里就出现过
// RejectDrop 与 PassRule，漏掉它们会把策略组当成真实节点，
// 切过去必然 404。
var groupTypes = map[string]bool{
	"Selector": true, "URLTest": true, "Fallback": true, "LoadBalance": true,
	"Direct": true, "Reject": true, "RejectDrop": true, "Pass": true,
	"PassRule": true, "Compatible": true,
	// 明确不是节点的类型，防止将来出现别的写法
	"Relay": true,
}

// ---------- 数据形状 ----------

// Node 是一个候选节点。
type Node struct {
	Name  string `json:"name"`
	Group string `json:"group"` // 切换它要动哪个组
}

// Result 是单个节点的测试结果。
type Result struct {
	Name string `json:"name"`
	// NCR 是 ncr 探针的落点（如 "google.com" 或 "google.com.hk"）。
	NCR string `json:"ncr"`
	// Region 是从落点解析出的地区码（US / HK / 其他 / 受限 / 空）。
	Region string `json:"region"`
	// NCRFailReason 非空说明探针没返回，附原因。
	NCRFailReason string `json:"ncrFailReason,omitempty"`
	// GitHub 是走该节点访问 GitHub API 的状态码，0 表示不通。
	GitHub int `json:"github"`
	// GitHubNote 是 GitHub 不通时的原因。
	GitHubNote string `json:"githubNote,omitempty"`
	// ExitIP 是出口 IP（可能为空，取不到不影响判定）。
	ExitIP string `json:"exitIp,omitempty"`
	// Score 是综合评分（越高越好），用于排序。
	Score int `json:"score"`
	// Verdict 是一句话结论。
	Verdict string `json:"verdict"`
	// VerdictID 是结论的分类标识，供前端上色与测试断言用。
	VerdictID string `json:"verdictId,omitempty"`
	// Elapsed 是测这个节点花的秒数。
	Elapsed float64 `json:"elapsed"`
}

// 结论分类
const (
	VerdictBest       = "best"       // 推荐
	VerdictUsable     = "usable"     // 可用
	VerdictPartial    = "partial"    // 部分可用
	VerdictBad        = "bad"        // 不可用
	VerdictSwitchFail = "switch-fail" // 切不过去
)

// Progress 是扫描进度（供界面轮询）。
type Progress struct {
	// Running 为 true 表示还在跑。
	Running bool `json:"running"`
	// Done / Total 是进度计数。
	Done  int `json:"done"`
	Total int `json:"total"`
	// Current 是正在测的节点名。
	Current string `json:"current"`
	// Results 是已完成的结果（按完成顺序）。
	Results []Result `json:"results"`
	// Error 非空表示扫描整体失败。
	Error string `json:"error,omitempty"`
	// StartedAt / FinishedAt 是起止时间。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
	// Group 是本次测试所用的组。
	Group string `json:"group"`
	// RestoredTo 是扫描结束后恢复到的节点（应等于开始前的那个）。
	RestoredTo string `json:"restoredTo,omitempty"`
}

// ---------- FlClash API 客户端 ----------

// Client 访问 FlClash 的外部控制接口。
type Client struct {
	API  string
	HTTP *http.Client
}

// NewClient 构造客户端。api 留空用 DefaultAPI。
func NewClient(api string) *Client {
	if strings.TrimSpace(api) == "" {
		api = DefaultAPI
	}
	return &Client{
		API: strings.TrimRight(api, "/"),
		HTTP: &http.Client{
			Timeout: 15 * time.Second,
			// 这是本机回环接口，绝不能走环境里的代理
			Transport: &http.Transport{Proxy: nil},
		},
	}
}

// proxyEntry 是 /proxies 响应里的一项。
type proxyEntry struct {
	Type string   `json:"type"`
	Now  string   `json:"now"`
	All  []string `json:"all"`
}

// proxiesResp 是 /proxies 的响应。
type proxiesResp struct {
	Proxies map[string]proxyEntry `json:"proxies"`
}

// GroupInfo 描述一个策略组。
type GroupInfo struct {
	Name string `json:"name"`
	Now  string `json:"now"`
	// NodeCount 是该组直接含有的真实节点数。
	NodeCount int `json:"nodeCount"`
}

// Groups 列出所有含真实节点的策略组。
func (c *Client) Groups(ctx context.Context) ([]GroupInfo, error) {
	pr, err := c.proxies(ctx)
	if err != nil {
		return nil, err
	}
	var out []GroupInfo
	for name, g := range pr.Proxies {
		if g.Type != "Selector" && g.Type != "URLTest" && g.Type != "Fallback" {
			continue
		}
		n := 0
		for _, m := range g.All {
			if p, ok := pr.Proxies[m]; ok && !groupTypes[p.Type] {
				n++
			}
		}
		// 只保留真正含节点的组：那些"全球直连""全球拦截"之类的空组没意义
		if n == 0 {
			continue
		}
		out = append(out, GroupInfo{Name: name, Now: g.Now, NodeCount: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Nodes 列出某个组里的真实节点。
//
// group 留空时自动挑一个：优先名字里带"节点选择"的（这是
// 常见的订阅约定），否则取含节点最多的那个组。
func (c *Client) Nodes(ctx context.Context, group string) ([]Node, string, error) {
	pr, err := c.proxies(ctx)
	if err != nil {
		return nil, "", err
	}

	if group == "" {
		group = pickGroup(pr)
	}
	g, ok := pr.Proxies[group]
	if !ok {
		return nil, "", fmt.Errorf("找不到策略组 %q", group)
	}

	var out []Node
	seen := map[string]bool{}
	for _, m := range g.All {
		p, ok := pr.Proxies[m]
		if !ok || groupTypes[p.Type] || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, Node{Name: m, Group: group})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, group, nil
}

// pickGroup 挑一个合适的默认组。
func pickGroup(pr proxiesResp) string {
	best, bestN := "", 0
	for name, g := range pr.Proxies {
		if g.Type != "Selector" {
			continue
		}
		if strings.Contains(name, "节点选择") || strings.Contains(name, "Proxy") {
			return name
		}
		n := 0
		for _, m := range g.All {
			if p, ok := pr.Proxies[m]; ok && !groupTypes[p.Type] {
				n++
			}
		}
		if n > bestN {
			best, bestN = name, n
		}
	}
	return best
}

func (c *Client) proxies(ctx context.Context) (proxiesResp, error) {
	var pr proxiesResp
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.API+"/proxies", nil)
	if err != nil {
		return pr, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return pr, fmt.Errorf("连不上 FlClash 接口（%s）：%w。"+
			"请在 FlClash 里开启 External Controller", c.API, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return pr, fmt.Errorf("接口返回 %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return pr, fmt.Errorf("响应无法解析：%w", err)
	}
	return pr, nil
}

// Select 把一个组切到指定节点。
//
// 组名常带 emoji 与空格，路径必须转义 —— 否则 FlClash 会返回 404。
//
// 会重试：实测连续切换几十次后，FlClash 偶发返回 404
// (`{"message":"Resource not found"}`)，而同一个节点过一会儿再切就正常了。
// 这是内核侧重建代理列表时的瞬时状态，不是节点不存在，
// 所以不能一次失败就判"切不过去"。
func (c *Client) Select(ctx context.Context, group, node string) error {
	var lastErr error
	for attempt := 0; attempt < selectAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = c.selectOnce(ctx, group, node)
		if lastErr == nil {
			return nil
		}
		if attempt < selectAttempts-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return lastErr
}

// selectAttempts 是切换的重试次数。
const selectAttempts = 3

func (c *Client) selectOnce(ctx context.Context, group, node string) error {
	body, _ := json.Marshal(map[string]string{"name": node})
	u := c.API + "/proxies/" + url.PathEscape(group)

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("切换请求失败：%w", err)
	}
	defer resp.Body.Close()
	// 成功时 FlClash 返回 204
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("切换失败（HTTP %d）：%s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// Current 返回某个组当前选中的节点。
func (c *Client) Current(ctx context.Context, group string) (string, error) {
	pr, err := c.proxies(ctx)
	if err != nil {
		return "", err
	}
	if g, ok := pr.Proxies[group]; ok {
		return g.Now, nil
	}
	return "", fmt.Errorf("找不到策略组 %q", group)
}

// ---------- 探测 ----------

// Options 控制扫描行为。
type Options struct {
	// API 是 FlClash 接口地址，留空用默认。
	API string
	// Group 是策略组，留空自动挑。
	Group string
	// ProxyScheme 是本地代理的协议，默认 http。
	// 实测本机 http://7890 与 socks5h://7891 都可用。
	ProxyScheme string
	// ProxyPort 是本地代理端口，默认 7890。
	ProxyPort int
	// Timeout 是单节点单次探测的超时，默认 8 秒。
	Timeout time.Duration
	// Settle 是切换节点后的等待时长，默认 600 毫秒。
	// 太短会测到上一个节点的结果。
	Settle time.Duration
	// Limit 限制最多测几个（0 = 全部）。给快速试用。
	Limit int
	// Filter 只测名字含此串的节点（如 "US"）。
	Filter string
}

func (o Options) timeout() time.Duration {
	if o.Timeout <= 0 {
		return 8 * time.Second
	}
	return o.Timeout
}

func (o Options) settle() time.Duration {
	if o.Settle <= 0 {
		return 600 * time.Millisecond
	}
	return o.Settle
}

func (o Options) proxyURL() string {
	scheme := o.ProxyScheme
	if scheme == "" {
		scheme = "http"
	}
	port := o.ProxyPort
	if port == 0 {
		port = 7890
	}
	return fmt.Sprintf("%s://127.0.0.1:%d", scheme, port)
}

// Probe 是给测试用的探测函数签名。
type Probe func(ctx context.Context, proxyURL, target string) (status int, effectiveURL, body string, errMsg string)

// ---------- 扫描器 ----------

// Scanner 管理一次批量扫描的状态，支持进度查询。
//
// 为什么做成"可查询的对象"而不是一个阻塞函数：扫几十个节点要几分钟，
// HTTP 请求等不了那么久。界面靠轮询 /api/nodes/scan 拿进度。
type Scanner struct {
	mu   sync.Mutex
	prog Progress

	cancel context.CancelFunc
}

// NewScanner 构造扫描器。
func NewScanner() *Scanner { return &Scanner{} }

// Progress 返回当前进度的快照。
func (s *Scanner) Progress() Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 复制一份，避免调用方读到正在被写的切片
	p := s.prog
	p.Results = append([]Result(nil), s.prog.Results...)
	return p
}

// Running 表示是否有扫描在进行。
func (s *Scanner) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prog.Running
}

// Cancel 中止当前扫描。
func (s *Scanner) Cancel() {
	s.mu.Lock()
	c := s.cancel
	s.mu.Unlock()
	if c != nil {
		c()
	}
}

func (s *Scanner) setRunning(running bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if running && s.prog.Running {
		return false // 已经在跑了，不重复启动
	}
	s.prog.Running = running
	return true
}

// Scan 开始扫描。立即返回，进度靠 Progress() 查。
func (s *Scanner) Scan(opts Options) error {
	if !s.setRunning(true) {
		return fmt.Errorf("已有一个扫描在进行中")
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.prog = Progress{
		Running:   true,
		StartedAt: time.Now().Format(time.RFC3339),
	}
	s.mu.Unlock()

	go s.run(ctx, opts)
	return nil
}

func (s *Scanner) run(ctx context.Context, opts Options) {
	defer func() {
		s.mu.Lock()
		s.prog.Running = false
		s.prog.Current = ""
		s.prog.FinishedAt = time.Now().Format(time.RFC3339)
		s.cancel = nil
		s.mu.Unlock()
	}()

	fail := func(msg string) {
		s.mu.Lock()
		s.prog.Error = msg
		s.mu.Unlock()
	}

	cli := NewClient(opts.API)

	nodes, group, err := cli.Nodes(ctx, opts.Group)
	if err != nil {
		fail(err.Error())
		return
	}
	if opts.Filter != "" {
		var filtered []Node
		for _, n := range nodes {
			if strings.Contains(strings.ToUpper(n.Name), strings.ToUpper(opts.Filter)) {
				filtered = append(filtered, n)
			}
		}
		nodes = filtered
	}
	if opts.Limit > 0 && len(nodes) > opts.Limit {
		nodes = nodes[:opts.Limit]
	}
	if len(nodes) == 0 {
		fail("没有匹配的节点可测")
		return
	}

	// 记住开始前的节点，测完恢复 —— 不能把用户的当前选择改跑了
	orig, _ := cli.Current(ctx, group)

	s.mu.Lock()
	s.prog.Total = len(nodes)
	s.prog.Group = group
	s.mu.Unlock()

	proxy := opts.proxyURL()
	timeout := opts.timeout()

	for i, n := range nodes {
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.prog.Current = n.Name
		s.mu.Unlock()

		start := time.Now()

		if err := cli.Select(ctx, group, n.Name); err != nil {
			// 切不过去就跳过，记一条说明
			s.appendResult(Result{
				Name:      n.Name,
				Verdict:   "切换失败：" + err.Error(),
				VerdictID: VerdictSwitchFail,
				Elapsed:   time.Since(start).Seconds(),
			})
			s.bumpDone()
			continue
		}
		// 切完要等一下，否则可能测到的还是上一个节点的结果
		select {
		case <-ctx.Done():
			return
		case <-time.After(opts.settle()):
		}

		r := probeNode(ctx, proxy, timeout)
		r.Name = n.Name
		r.Elapsed = time.Since(start).Seconds()
		decide(&r)

		s.appendResult(r)
		s.bumpDone()
		_ = i
	}

	// 恢复原节点
	if orig != "" {
		if err := cli.Select(ctx, group, orig); err == nil {
			s.mu.Lock()
			s.prog.RestoredTo = orig
			s.mu.Unlock()
		}
	}
}

func (s *Scanner) appendResult(r Result) {
	s.mu.Lock()
	s.prog.Results = append(s.prog.Results, r)
	s.mu.Unlock()
}

func (s *Scanner) bumpDone() {
	s.mu.Lock()
	s.prog.Done++
	s.mu.Unlock()
}

// ---------- 单节点探测 ----------

func curlPath() string {
	if root := os.Getenv("SystemRoot"); root != "" {
		p := root + `\System32\curl.exe`
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("curl"); err == nil {
		return p
	}
	return ""
}

// runProbe 执行一次 curl，返回状态码、最终 URL、正文。
func runProbe(ctx context.Context, proxy, target string, follow bool) (int, string, string, string) {
	return runProbeT(ctx, proxy, target, follow, 0)
}

// runProbeT 是带超时的版本。timeout 为 0 时用默认 8 秒。
func runProbeT(ctx context.Context, proxy, target string, follow bool,
	timeout time.Duration) (int, string, string, string) {

	curl := curlPath()
	if curl == "" {
		return 0, "", "", "找不到 curl.exe"
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	secs := int(timeout.Seconds())
	if secs < 1 {
		secs = 1
	}

	args := []string{"-s", "-o", "-", "-w", "\n__M__%{http_code} %{url_effective}",
		"--ssl-no-revoke", "-m", fmt.Sprintf("%d", secs)}
	if follow {
		args = append(args, "-L")
	}
	if proxy != "" {
		args = append(args, "-x", proxy)
	} else {
		args = append(args, "--noproxy", "*")
	}
	args = append(args, target)

	cmd := exec.CommandContext(ctx, curl, args...)
	hideWindow(cmd)

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	text := stdout.String()
	code, eff := 0, ""
	if i := strings.LastIndex(text, "\n__M__"); i >= 0 {
		meta := strings.TrimSpace(text[i+len("\n__M__"):])
		// meta 形如 "200 https://www.google.com/"
		parts := strings.SplitN(meta, " ", 2)
		if len(parts) > 0 {
			fmt.Sscanf(parts[0], "%d", &code)
		}
		if len(parts) > 1 {
			eff = parts[1]
		}
		text = text[:i]
	}

	errMsg := ""
	if code == 0 {
		errMsg = pickErr(stderr.String())
		if errMsg == "" && err != nil {
			errMsg = err.Error()
		}
	}
	return code, eff, text, errMsg
}

var errKeys = regexp.MustCompile(`(?i)(CRYPT_E\w+|failed to receive handshake|curl: \(\d+\)|could not resolve|connection refused|timed out|Empty reply|Connection reset|SSL certificate)`)

// pickErr 从 stderr 里挑一句有信息量的话。
//
// 注意：curl 的进度条与错误有时会写在同一行（尤其非 -s 模式下），
// 所以不能简单地"含 --:--:-- 就跳过"——那样会把错误一起丢掉。
// 判据是：先看有没有错误关键词，有就取；没有才当进度条丢掉。
func pickErr(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		if !errKeys.MatchString(l) {
			continue // 没错误关键词，跳过（进度条、统计表头等）
		}
		// 有错误关键词：把进度条前缀剥掉，留下有用的部分
		if i := strings.Index(l, "* "); i >= 0 && errKeys.MatchString(l[i+2:]) {
			l = l[i+2:]
		}
		return strings.TrimSpace(l)
	}
	return ""
}

// probeNode 测一个节点（假定已经切过去了）。
func probeNode(ctx context.Context, proxy string, timeout time.Duration) Result {
	var r Result

	// 1) ncr 探针 —— 最重要的一项
	r.NCR, r.Region, r.NCRFailReason = probeNCR(ctx, proxy, timeout)

	// 2) GitHub 连通
	r.GitHub, r.GitHubNote = probeGitHub(ctx, proxy, timeout)

	// 3) 出口 IP（拿不到不影响判定）
	ipCode, _, body, _ := runProbeT(ctx, proxy, "https://api.ipify.org", false, timeout)
	if ipCode == 200 {
		ip := strings.TrimSpace(body)
		if regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`).MatchString(ip) {
			r.ExitIP = ip
		}
	}
	return r
}

// ProbeNCR 跑一次 ncr 探针，返回落点、地区码与失败原因。
//
// 导出是为了让外部工具（如临时验证程序）能复用同一套判定，
// 避免两处实现漂移。
func ProbeNCR(ctx context.Context, proxy string) (ncr, region, failReason string) {
	return probeNCR(ctx, proxy, 0)
}

// probeNCR 跑 ncr 探针。
//
// 与 GitHub 探测同理，也要重试：这个节点对 Google 的连接同样抖动，
// 单次"无返回"不能断言节点不可用。
//
// 注意重试策略与 GitHub 不同：ncr 一旦拿到落点就确定（落 .hk 就是 .hk，
// 不会重试成 .com），所以只对"完全没返回"的情况重试。
func probeNCR(ctx context.Context, proxy string, timeout time.Duration) (ncr, region, failReason string) {
	const attempts = 3
	var lastFail string

	for i := 0; i < attempts; i++ {
		if ctx.Err() != nil {
			break
		}
		_, eff, _, errMsg := runProbeT(ctx, proxy, "https://www.google.com/ncr", true, timeout)

		if eff != "" {
			// 拿到落点就是确定的结果，不再重试
			switch {
			case strings.Contains(eff, "google.com.hk"):
				return "google.com.hk", "HK", ""
			case regexp.MustCompile(`google\.(cn|ru|ir)`).MatchString(eff):
				return eff, "受限", ""
			case regexp.MustCompile(`google\.com/?$`).MatchString(eff) ||
				strings.HasSuffix(eff, "/ncr"):
				return "google.com", "US", ""
			default:
				return eff, "其他", ""
			}
		}

		lastFail = errMsg
		if lastFail == "" {
			lastFail = fmt.Sprintf("第 %d 次无返回", i+1)
		}
		if i < attempts-1 {
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
			}
		}
	}

	if lastFail == "" {
		lastFail = fmt.Sprintf("重试 %d 次均无返回", attempts)
	} else {
		lastFail += fmt.Sprintf("（重试 %d 次）", attempts)
	}
	return "", "", lastFail
}

// ProbeGitHub 测 GitHub API 是否可达，返回状态码与失败原因。
//
// 导出是为了让外部工具（如临时验证程序）复用同一套探测。
func ProbeGitHub(ctx context.Context, proxy string) (code int, note string) {
	return probeGitHub(ctx, proxy, 0)
}

// probeGitHub 测 GitHub API 是否可达。
//
// ★ 必须重试：实测同一节点连续 10 次探测，单次成功率只有 20%，
// 而"最多重试 3 次"能到 80%。也就是说单次探测有八成概率把
// 一个其实能用的节点误判成"GitHub 不通"。
//
// 为什么会这样：代理隧道建好后，对端有时不回 TLS 握手
//（stderr 里是 failed to receive handshake），失败是间歇性的。
// 这种抖动只能靠重试抹平，单次采样说明不了问题。
func probeGitHub(ctx context.Context, proxy string, timeout time.Duration) (code int, note string) {
	const attempts = 3
	var lastNote string

	for i := 0; i < attempts; i++ {
		if ctx.Err() != nil {
			break
		}
		c, _, _, errMsg := runProbeT(ctx, proxy, "https://api.github.com", false, timeout)
		// 拿到任何 HTTP 响应都算通（含 4xx/5xx —— 链路是好的）
		if c > 0 {
			return c, ""
		}
		lastNote = errMsg
		if lastNote == "" {
			lastNote = fmt.Sprintf("第 %d 次无响应", i+1)
		}
		// 换一次之间的短暂间隔，避免连续撞上同一个瞬时故障
		if i < attempts-1 {
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
			}
		}
	}

	note = lastNote
	if note == "" {
		note = fmt.Sprintf("重试 %d 次均无响应", attempts)
	} else {
		note += fmt.Sprintf("（重试 %d 次）", attempts)
	}
	return 0, note
}

// ScoreOf 按地区与 GitHub 结果算分并给结论。
// 导出给外部工具复用。
func ScoreOf(region string, github int, ncrFail string) (int, string) {
	r := Result{Region: region, GitHub: github, NCRFailReason: ncrFail}
	decide(&r)
	return r.Score, r.Verdict
}

// ---------- 判定 ----------

// decide 算出评分与一句话结论。
//
// 评分：ncr 落美区是硬指标（Gemini 网页版靠它），GitHub 通是加分项。
// 两者都过才算"推荐"。
func decide(r *Result) {
	if r.VerdictID == VerdictSwitchFail {
		r.Score = 0
		return
	}

	score := 0
	switch r.Region {
	case "US":
		score += 60
	case "其他":
		score += 20
	}
	if r.GitHub > 0 && r.GitHub < 500 {
		score += 40
	}
	r.Score = score

	gitHubOK := r.GitHub > 0 && r.GitHub < 500

	switch {
	case r.Region == "US" && gitHubOK:
		r.VerdictID = VerdictBest
		r.Verdict = "推荐 —— 美区判定 + GitHub 可达"
	case r.Region == "US":
		r.VerdictID = VerdictUsable
		r.Verdict = "可用 —— 美区判定，但 GitHub 不通"
	case gitHubOK:
		r.VerdictID = VerdictPartial
		r.Verdict = "部分可用 —— GitHub 通，但 Google 判为 " + r.Region
	case r.NCRFailReason != "":
		r.VerdictID = VerdictBad
		r.Verdict = "不可用 —— 探针无返回（" + r.NCRFailReason + "）"
	case r.Region == "HK":
		r.VerdictID = VerdictBad
		r.Verdict = "不可用 —— 被判为香港/中国，Gemini 会被拦"
	default:
		r.VerdictID = VerdictBad
		r.Verdict = "不可用 —— 落点 " + r.NCR
	}
}

// hideWindow 在 Windows 上让子进程不弹控制台窗口。
func hideWindow(cmd *exec.Cmd) { applyHideWindow(cmd) }
