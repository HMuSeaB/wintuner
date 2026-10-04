package netdiag

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestClassifyIP(t *testing.T) {
	cases := []struct {
		proxy, hosting, mobile bool
		want                   string
	}{
		{false, false, false, "住宅 / 干净"},
		{true, false, false, "代理"},
		{false, true, false, "机房"},
		{true, true, false, "代理 + 机房"},
		{false, false, true, "移动网络"},
		{true, true, true, "代理 + 机房 + 移动网络"},
	}
	for _, c := range cases {
		if got := classifyIP(c.proxy, c.hosting, c.mobile); got != c.want {
			t.Errorf("classifyIP(%v,%v,%v) = %q, 期望 %q",
				c.proxy, c.hosting, c.mobile, got, c.want)
		}
	}
}

func TestCurlResultJudgement(t *testing.T) {
	cases := []struct {
		code      int
		ok        bool
		reachable bool
	}{
		{200, true, true},
		{204, true, true},
		{301, true, true},   // 重定向算通
		{302, true, true},
		{401, false, true},  // 拿到响应就算可达
		{403, false, true},
		{404, false, true},
		{500, false, false},
		{502, false, false},
		{0, false, false}, // 完全没拿到
	}
	for _, c := range cases {
		r := curlResult{Code: c.code}
		if r.OK() != c.ok {
			t.Errorf("code=%d: OK() = %v, 期望 %v", c.code, r.OK(), c.ok)
		}
		if r.Reachable() != c.reachable {
			t.Errorf("code=%d: Reachable() = %v, 期望 %v", c.code, r.Reachable(), c.reachable)
		}
	}
}

func TestCodeText(t *testing.T) {
	if got := codeText(curlResult{Code: 0}); got != "000" {
		t.Errorf("code=0 应当显示 000，实际 %q", got)
	}
	if got := codeText(curlResult{Code: 200}); got != "200" {
		t.Errorf("code=200 应当显示 200，实际 %q", got)
	}
}

func TestPickErrLine(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		want   string
	}{
		{
			name: "Schannel 吊销错误要完整保留",
			stderr: "  % Total    % Received % Xferd\n" +
				"  0     0    0     0    0     0      0      0 --:--:-- --:--:-- --:--:--     0* schannel: disabled automatic use of client certificate\n" +
				"* schannel: next InitializeSecurityContext failed: CRYPT_E_REVOCATION_OFFLINE (0x80092013) - 由于吊销服务器已脱机，吊销功能无法检查吊销。\n",
			want: "schannel: next InitializeSecurityContext failed: CRYPT_E_REVOCATION_OFFLINE (0x80092013) - 由于吊销服务器已脱机，吊销功能无法检查吊销。",
		},
		{
			name:   "空 stderr",
			stderr: "",
			want:   "无输出",
		},
		{
			name:   "无匹配关键词时给第一行",
			stderr: "something weird happened\n",
			want:   "something weird happened",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pickErrLine(c.stderr)
			if got != c.want {
				t.Errorf("pickErrLine() = %q\n期望 %q", got, c.want)
			}
		})
	}
}

func TestPickErrLinePrefersCryptE(t *testing.T) {
	// stderr 里有多条匹配时，CRYPT_E 那条信息量最大，应当优先
	stderr := "* Connected to example.com\n" +
		"* schannel: some other message\n" +
		"* schannel: next InitializeSecurityContext failed: CRYPT_E_REVOCATION_OFFLINE (0x80092013) - 吊销服务器脱机\n" +
		"curl: (35) schannel: failed\n"
	got := pickErrLine(stderr)
	if !strings.Contains(got, "CRYPT_E") {
		t.Errorf("应当优先返回含 CRYPT_E 的那条，实际 %q", got)
	}
}

func TestIPV4Re(t *testing.T) {
	valid := []string{"1.2.3.4", "255.255.255.255", "0.0.0.0", "104.28.152.129"}
	for _, s := range valid {
		if !ipv4Re.MatchString(s) {
			t.Errorf("%q 应当被识别为 IPv4", s)
		}
	}
	invalid := []string{
		"", "not an ip", "1.2.3", "1.2.3.4.5",
		"<html>error</html>", "1.2.3.4\n", "::1",
	}
	for _, s := range invalid {
		if ipv4Re.MatchString(s) {
			t.Errorf("%q 不该被识别为 IPv4", s)
		}
	}
}

func TestSummarize(t *testing.T) {
	cases := []struct {
		name   string
		checks []Check
		want   string
	}{
		{
			name:   "全通过",
			checks: []Check{{Title: "A", Level: LevelOK}, {Title: "B", Level: LevelOK}},
			want:   "各项检测均正常。",
		},
		{
			name:   "有失败",
			checks: []Check{{Title: "吊销对比", Level: LevelFail}, {Title: "B", Level: LevelOK}},
			want:   "有 1 项失败：吊销对比",
		},
		{
			name:   "只有警告",
			checks: []Check{{Title: "X", Level: LevelWarn}, {Title: "Y", Level: LevelOK}},
			want:   "基本正常，1 项需留意：X",
		},
		{
			name:   "失败优先于警告",
			checks: []Check{{Title: "X", Level: LevelWarn}, {Title: "Y", Level: LevelFail}},
			want:   "有 1 项失败：Y",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := summarize(c.checks); got != c.want {
				t.Errorf("summarize() = %q, 期望 %q", got, c.want)
			}
		})
	}
}

func TestOptionsDefaults(t *testing.T) {
	var o Options
	if o.timeout() != 12*time.Second {
		t.Errorf("默认超时应为 12s，实际 %v", o.timeout())
	}
	if got := o.ports(); len(got) != 3 || got[0] != 7889 {
		t.Errorf("默认端口应为 7889/7890/7891，实际 %v", got)
	}

	o2 := Options{Timeout: 3 * time.Second, ProxyPorts: []int{1080}}
	if o2.timeout() != 3*time.Second {
		t.Errorf("指定超时未生效")
	}
	if got := o2.ports(); len(got) != 1 || got[0] != 1080 {
		t.Errorf("指定端口未生效: %v", got)
	}
}

func TestFindCurl(t *testing.T) {
	// 这个环境下应当能找到 curl（Windows 自带或 PATH 里）
	p := findCurl()
	if p == "" {
		t.Skip("本机找不到 curl，跳过")
	}
	if !strings.Contains(strings.ToLower(p), "curl") {
		t.Errorf("findCurl 返回的路径不含 curl: %q", p)
	}
}

// TestSummarizErrShortAttribution 验证 CRYPT_E 的归因不会误导。
//
// 关键点：带了 --ssl-no-revoke 还失败时，说明问题不在吊销检查
// （那是代理或节点的问题）。这时候再说"吊销检查失败"，
// 用户会以为加个参数就能解决——错的引导比不说更糟。
func TestSummarizErrShortAttribution(t *testing.T) {
	err := "SSL/TLS 握手失败（本机常见的 CRYPT_E_REVOCATION_OFFLINE 就归在这一类）"

	// 没加 --ssl-no-revoke → 归因于吊销检查，正确
	plain := curlResult{Code: 0, Err: err, NoRevoke: false}
	if got := summarizErrShort(plain); !strings.Contains(got, "CRYPT_E") {
		t.Errorf("未绕过吊销时应当提 CRYPT_E，实际 %q", got)
	}

	// 加了 --ssl-no-revoke → 不能再归因于吊销检查
	skipped := curlResult{Code: 0, Err: err, NoRevoke: true}
	got := summarizErrShort(skipped)
	// 判据：不能带 CRYPT_E 这个标识，也不能把吊销当成"原因"
	// （文案里提到"已绕过吊销检查"是可以的，那是澄清不是归因）
	if strings.Contains(got, "CRYPT_E") || strings.Contains(got, "吊销检查失败") {
		t.Errorf("已绕过吊销时不该再归因于吊销检查，实际 %q", got)
	}
	if !strings.Contains(got, "已绕过") {
		t.Errorf("应当说明已经绕过吊销检查，实际 %q", got)
	}
}

// TestSummarizErrShortTruncates 验证长错误会被截断，不至于撑破表格。
func TestSummarizErrShortTruncates(t *testing.T) {
	long := strings.Repeat("x", 200)
	got := summarizErrShort(curlResult{Code: 0, Err: long})
	if len(got) > 45 {
		t.Errorf("备注过长（%d 字）：%q", len(got), got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("截断应当带省略号，实际 %q", got)
	}
}

func TestCurlExitText(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{6, "无法解析主机名（DNS 失败）"},
		{7, "连不上目标（连接被拒）"},
		{28, "超时"},
		{35, "SSL/TLS 握手失败（本机常见的 CRYPT_E_REVOCATION_OFFLINE 就归在这一类）"},
		{60, "证书校验失败"},
		{52, "服务器返回了空响应"},
		{56, "接收数据时断开"},
		{999, "curl 退出码 999"},
	}
	for _, c := range cases {
		if got := curlExitText(c.code); got != c.want {
			t.Errorf("curlExitText(%d) = %q, 期望 %q", c.code, got, c.want)
		}
	}
}

func TestReadableErr(t *testing.T) {
	// stderr 里有 curl 自己的说明时，优先用那句——信息最全
	if got := readableErr(fmt.Errorf("exit status 35"),
		"some noise\ncurl: (35) schannel: failed to connect\n"); got !=
		"curl: (35) schannel: failed to connect" {
		t.Errorf("应当优先用 curl 自己的说明，实际 %q", got)
	}

	// 没有 curl 说明时翻译退出码：跑一条必定失败的命令拿到真的 ExitError
	cmd := exec.Command(fakeExitCmd(), fakeExitArgs()...)
	err := cmd.Run()
	if err == nil {
		t.Skip("本平台无法造出失败命令，跳过")
	}
	got := readableErr(err, "")
	if got == "" {
		t.Error("readableErr 不该返回空")
	}
	// 关键是别把 "exit status 3" 原样丢给界面
	if strings.HasPrefix(got, "exit status") {
		t.Errorf("readableErr 应当翻译退出码而不是原样返回，实际 %q", got)
	}
	t.Logf("退出码翻译结果: %q", got)
}

// fakeExitCmd 返回一条能以指定码退出的命令。
func fakeExitCmd() string {
	if runtime.GOOS == "windows" {
		return "cmd"
	}
	return "sh"
}

// fakeExitArgs 是配合 fakeExitCmd 的参数（退出码 3）。
func fakeExitArgs() []string {
	if runtime.GOOS == "windows" {
		return []string{"/c", "exit 3"}
	}
	return []string{"-c", "exit 3"}
}

func TestMin(t *testing.T) {
	if min(3*time.Second, 5*time.Second) != 3*time.Second {
		t.Error("min 应返回较小的那个")
	}
	if min(5*time.Second, 3*time.Second) != 3*time.Second {
		t.Error("min 与参数顺序无关")
	}
}
