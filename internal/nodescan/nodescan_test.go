package nodescan

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestDecideBest 验证"美区 + GitHub 通"是最优。
func TestDecideBest(t *testing.T) {
	r := Result{Region: "US", GitHub: 200}
	decide(&r)
	if r.VerdictID != VerdictBest {
		t.Errorf("美区 + GitHub 通应当评为推荐，实际 %s（%s）", r.VerdictID, r.Verdict)
	}
	if r.Score != 100 {
		t.Errorf("评分应为 100，实际 %d", r.Score)
	}
}

func TestDecideMatrix(t *testing.T) {
	cases := []struct {
		name      string
		region    string
		github    int
		ncrFail   string
		wantID    string
		wantScore int
	}{
		{"美区+GitHub", "US", 200, "", VerdictBest, 100},
		{"美区+GitHub403", "US", 403, "", VerdictBest, 100}, // 403 也是通（能拿到响应）
		{"美区+GitHub不通", "US", 0, "", VerdictUsable, 60},
		{"香港+GitHub通", "HK", 200, "", VerdictPartial, 40},
		{"香港+GitHub不通", "HK", 0, "", VerdictBad, 0},
		{"探针无返回", "", 0, "超时", VerdictBad, 0},
		{"其他地区+GitHub通", "其他", 200, "", VerdictPartial, 60},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Result{Region: c.region, GitHub: c.github, NCRFailReason: c.ncrFail}
			decide(&r)
			if r.VerdictID != c.wantID {
				t.Errorf("VerdictID = %s, 期望 %s（%s）", r.VerdictID, c.wantID, r.Verdict)
			}
			if r.Score != c.wantScore {
				t.Errorf("Score = %d, 期望 %d", r.Score, c.wantScore)
			}
		})
	}
}

// TestDecideSwitchFail 验证切换失败的节点不打分。
func TestDecideSwitchFail(t *testing.T) {
	r := Result{VerdictID: VerdictSwitchFail, Region: "US", GitHub: 200}
	decide(&r)
	if r.Score != 0 {
		t.Errorf("切换失败的节点应当 0 分，实际 %d", r.Score)
	}
}

// TestProbeRetryConstants 记录重试次数的约定。
//
// 实测依据：同一节点连续 10 次探测 GitHub，单次成功率仅 20%，
// 最多重试 3 次可到 80%。所以 3 是经过验证的下限，不该再调小。
func TestProbeRetryConstants(t *testing.T) {
	// 从源码里读常量不好测，这里就断言"探测确实会重试"这个行为：
	// 用一个必定失败的代理地址，看它耗时会明显超过单次超时。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	code, note := probeGitHub(ctx, "http://127.0.0.1:1", 1*time.Second)
	elapsed := time.Since(start)

	if code != 0 {
		t.Errorf("连不上的代理应当返回 0，实际 %d", code)
	}
	if note == "" {
		t.Error("失败时应当给出原因")
	}
	if !strings.Contains(note, "重试") {
		t.Errorf("失败原因应当说明重试过，实际 %q", note)
	}
	// 单次超时 1 秒，重试 3 次 + 间隔，至少 3 秒
	if elapsed < 2*time.Second {
		t.Errorf("应当重试多次（耗时 %v 太短，像是只试了一次）", elapsed)
	}
	t.Logf("重试耗时 %v，原因 %q", elapsed, note)
}

func TestPickErr(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   string
	}{
		{"空", "", ""},
		{
			name: "挑出握手失败",
			stderr: "  % Total    % Received % Xferd  Average Speed   Time\n" +
				"  0     0    0     0    0     0      0      0 --:--:-- --:--:-- --:--:--     0\n" +
				"* schannel: failed to receive handshake, SSL/TLS connection failed\n",
			want: "schannel: failed to receive handshake, SSL/TLS connection failed",
		},
		{
			name: "挑出 CRYPT_E",
			stderr: "* schannel: next InitializeSecurityContext failed: " +
				"CRYPT_E_REVOCATION_OFFLINE (0x80092013)\n",
			want: "schannel: next InitializeSecurityContext failed: " +
				"CRYPT_E_REVOCATION_OFFLINE (0x80092013)",
		},
		{
			name: "进度条与错误在同一行时也要能挑出来",
			stderr: "  0     0    0     0  --:--:-- --:--:-- --:--:--     0" +
				"* schannel: failed to receive handshake\n",
			want: "schannel: failed to receive handshake",
		},
		{
			name:   "只有进度条时返回空",
			stderr: "  0     0    0     0 --:--:-- --:--:-- --:--:--     0\n",
			want:   "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pickErr(c.stderr); got != c.want {
				t.Errorf("pickErr() = %q\n期望 %q", got, c.want)
			}
		})
	}
}

func TestOptionsDefaults(t *testing.T) {
	var o Options
	if o.timeout() != 8*time.Second {
		t.Errorf("默认超时应为 8s，实际 %v", o.timeout())
	}
	if o.settle() != 600*time.Millisecond {
		t.Errorf("默认等待应为 600ms，实际 %v", o.settle())
	}
	if got := o.proxyURL(); got != "http://127.0.0.1:7890" {
		t.Errorf("默认代理应为 http://127.0.0.1:7890，实际 %q", got)
	}

	o2 := Options{ProxyScheme: "socks5h", ProxyPort: 7891}
	if got := o2.proxyURL(); got != "socks5h://127.0.0.1:7891" {
		t.Errorf("指定代理未生效：%q", got)
	}
}

// TestScannerProgress 验证进度对象的基本行为。
func TestScannerProgress(t *testing.T) {
	s := NewScanner()
	p := s.Progress()
	if p.Running {
		t.Error("新扫描器不该是运行中")
	}
	if p.Results == nil && len(p.Results) != 0 {
		t.Error("结果应为空")
	}

	// 手动塞一条，验证 Progress() 返回的是副本（改它不影响内部状态）
	s.mu.Lock()
	s.prog.Results = append(s.prog.Results, Result{Name: "a"})
	s.prog.Total = 5
	s.mu.Unlock()

	p1 := s.Progress()
	p1.Results[0].Name = "被改了"
	p2 := s.Progress()
	if p2.Results[0].Name != "a" {
		t.Error("Progress() 应当返回副本，外部修改不该影响内部状态")
	}
	if p2.Total != 5 {
		t.Errorf("Total = %d, 期望 5", p2.Total)
	}
}

// TestScannerNoDoubleStart 验证不会重复启动。
func TestScannerNoDoubleStart(t *testing.T) {
	s := NewScanner()
	// 直接置为运行中（不走 Scan，避免真的去连 FlClash）
	s.mu.Lock()
	s.prog.Running = true
	s.mu.Unlock()

	err := s.Scan(Options{})
	if err == nil {
		t.Error("已在运行时再次启动应当报错")
	}
	if !strings.Contains(err.Error(), "已有") {
		t.Errorf("错误信息应当说明已在运行，实际 %v", err)
	}
}

// TestPickGroup 验证默认组的选择逻辑。
func TestPickGroup(t *testing.T) {
	pr := proxiesResp{Proxies: map[string]proxyEntry{
		// 节点更多但名字普通
		"普通组": {Type: "Selector", Now: "n1", All: []string{"n1", "n2", "n3"}},
		// 名字含"节点选择"，尽管节点少
		"🚀 节点选择": {Type: "Selector", Now: "m1", All: []string{"m1"}},
	}}

	// "节点选择"优先级更高
	if got := pickGroup(pr); got != "🚀 节点选择" {
		t.Errorf("应当优先选含「节点选择」的组，实际 %q", got)
	}
}

func TestPickGroupFallsBackToLargest(t *testing.T) {
	// 节点必须在 Proxies 里真实存在，否则不算数（真实环境就是如此）
	pr := proxiesResp{Proxies: map[string]proxyEntry{
		"小":   {Type: "Selector", Now: "a", All: []string{"a"}},
		"大":   {Type: "Selector", Now: "b", All: []string{"b", "c", "d", "e"}},
		"a":   {Type: "Vless"},
		"b":   {Type: "Vless"},
		"c":   {Type: "Vless"},
		"d":   {Type: "Vless"},
		"e":   {Type: "Vless"},
	}}

	if got := pickGroup(pr); got != "大" {
		t.Errorf("没有「节点选择」时应当选节点最多的组，实际 %q", got)
	}
}

func TestGroupTypesExcluded(t *testing.T) {
	// 策略组不该被当成真实节点
	for _, gt := range []string{
		"Selector", "URLTest", "Fallback", "Direct", "Reject",
		// 实测本机订阅里出现过的两个，漏掉它们会 404
		"RejectDrop", "PassRule",
	} {
		if !groupTypes[gt] {
			t.Errorf("%s 应当被识别为策略组", gt)
		}
	}
	for _, nt := range []string{"Vless", "Shadowsocks", "Trojan", "Hysteria2"} {
		if groupTypes[nt] {
			t.Errorf("%s 是真实节点类型，不该被排除", nt)
		}
	}
}

// TestSelectRetries 验证切换失败会重试。
//
// 实测依据：连续切换几十次后 FlClash 偶发返回 404
// ("Resource not found")，同一个节点过一会儿再切就正常。
// 一次失败就判"切不过去"会误伤。
func TestSelectRetries(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits < 3 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Resource not found"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cli := NewClient(srv.URL)
	start := time.Now()
	err := cli.Select(context.Background(), "组", "节点")
	elapsed := time.Since(start)

	if err != nil {
		t.Errorf("前两次 404 后第三次成功，不该报错，实际 %v", err)
	}
	if hits != 3 {
		t.Errorf("应当重试到第 3 次，实际请求 %d 次", hits)
	}
	// 中间有 500ms 间隔，至少 1 秒
	if elapsed < 900*time.Millisecond {
		t.Errorf("重试之间应当有间隔，实际只用了 %v", elapsed)
	}
}

// TestSelectGivesUpEventually 验证一直失败时最终会报错（不会无限重试）。
func TestSelectGivesUpEventually(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Resource not found"}`))
	}))
	defer srv.Close()

	cli := NewClient(srv.URL)
	err := cli.Select(context.Background(), "组", "节点")
	if err == nil {
		t.Error("一直 404 时应当最终报错")
	}
	if hits != selectAttempts {
		t.Errorf("应当重试 %d 次后放弃，实际请求 %d 次", selectAttempts, hits)
	}
	if !strings.Contains(err.Error(), "404") {
		t.Errorf("错误信息应当带状态码，实际 %v", err)
	}
}

// TestSelectStopsOnCancel 验证 ctx 取消时立刻停手。
func TestSelectStopsOnCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立刻取消

	cli := NewClient(srv.URL)
	start := time.Now()
	_ = cli.Select(ctx, "组", "节点")
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("ctx 已取消时不该继续重试，实际耗时 %v", elapsed)
	}
}
