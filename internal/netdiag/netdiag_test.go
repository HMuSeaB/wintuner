package netdiag

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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

// TestSummarizErrShortAttribution 验证 CRYPT_E 的归因按证据来，不按退出码猜。
func TestSummarizErrShortAttribution(t *testing.T) {
	const cryptErr = "schannel: next InitializeSecurityContext failed: " +
		"CRYPT_E_REVOCATION_OFFLINE (0x80092013) - 由于吊销服务器已脱机，吊销功能无法检查吊销。"

	// 没加 --ssl-no-revoke → 归因于吊销检查，正确
	plain := curlResult{Code: 0, Err: cryptErr, Stderr: cryptErr, NoRevoke: false}
	if got := summarizErrShort(plain); !strings.Contains(got, "CRYPT_E") {
		t.Errorf("未绕过吊销时应当提 CRYPT_E，实际 %q", got)
	}

	// 加了 --ssl-no-revoke 仍报 CRYPT_E → 要说"参数可能没生效"，
	// 而不是含糊地说"问题在别处"
	skipped := curlResult{Code: 0, Err: cryptErr, Stderr: cryptErr, NoRevoke: true}
	got := summarizErrShort(skipped)
	if !strings.Contains(got, "未生效") {
		t.Errorf("已加参数仍失败时应当提示参数可能未生效，实际 %q", got)
	}
}

// TestSummarizErrShortTruncates 验证长错误会被截断，且不劈坏多字节字符。
func TestSummarizErrShortTruncates(t *testing.T) {
	long := strings.Repeat("x", 200)
	got := summarizErrShort(curlResult{Code: 0, Err: long})
	if len([]rune(got)) > 45 {
		t.Errorf("备注过长：%q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("截断应当带省略号，实际 %q", got)
	}
}

// TestTruncateRunesNotBytes 验证按字符截断，不会把中文劈成乱码。
//
// 早先用 e[:37] 按字节切，中文串被劈开后会显示成乱码方块
// （实测："原因未明" 结尾变成 "未��"）。
func TestTruncateRunesNotBytes(t *testing.T) {
	s := "SSL/TLS 握手失败（原因未明，可试 --ssl-no-revoke 排除吊销检查）"
	got := truncateRunes(s, 40)

	// 每个字符都必须是合法的（能被正确解码）
	if !utf8.ValidString(got) {
		t.Errorf("截断后不是合法 UTF-8：%q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("应当带省略号，实际 %q", got)
	}
	if strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("截断不该产生替换字符（乱码标志）：%q", got)
	}
	// 中文不该被截断在半个字符上
	body := strings.TrimSuffix(got, "...")
	if !strings.HasPrefix(s, body) {
		t.Errorf("截断结果应当是原文的前缀，实际 %q", got)
	}
}

// TestSummarizErrShortNoRevokeWording 验证已绕过吊销时的措辞不自相矛盾。
//
// "可试 --ssl-no-revoke" 出现在已经加了该参数的项里，读起来很怪。
func TestSummarizErrShortNoRevokeWording(t *testing.T) {
	r := curlResult{
		Code:     0,
		Err:      "SSL/TLS 握手失败（原因未明，可试 --ssl-no-revoke 排除吊销检查）",
		Stderr:   "schannel: failed to receive handshake",
		NoRevoke: true,
	}
	got := summarizErrShort(r)
	if strings.Contains(got, "可试 --ssl-no-revoke") {
		t.Errorf("已加该参数时不该再建议加它，实际 %q", got)
	}
}

// TestCurlExitText 验证退出码翻译会结合 stderr 证据。
//
// ★ 这是修过的一个真 bug：退出码 35 同时覆盖两种完全不同的故障，
// 光看码会把"节点没回握手"误报成"证书吊销问题"。
func TestCurlExitText(t *testing.T) {
	cases := []struct {
		name   string
		code   int
		stderr string
		want   string
	}{
		{
			name:   "35 + CRYPT_E 才是吊销问题",
			code:   35,
			stderr: "schannel: next InitializeSecurityContext failed: CRYPT_E_REVOCATION_OFFLINE (0x80092013) - 由于吊销服务器已脱机",
			want:   "证书吊销检查失败（加 --ssl-no-revoke 可绕过）",
		},
		{
			name:   "35 + 握手无响应是节点问题，不能说成吊销",
			code:   35,
			stderr: "* CONNECT tunnel established, response 200\n* schannel: failed to receive handshake, SSL/TLS connection failed",
			want:   "TLS 握手无响应 —— 隧道通了但对端没回握手，通常是节点/代理转发有问题",
		},
		{
			name:   "35 但 stderr 无线索时不乱下结论",
			code:   35,
			stderr: "",
			want:   "SSL/TLS 握手失败（原因未明，可试 --ssl-no-revoke 排除吊销检查）",
		},
		{
			name:   "证书过期",
			code:   60,
			stderr: "SSL certificate problem: certificate has expired",
			want:   "服务端证书已过期",
		},
		{
			name:   "自签证书",
			code:   60,
			stderr: "SSL certificate problem: self signed certificate",
			want:   "证书链不被信任",
		},
		{
			name:   "空响应",
			code:   52,
			stderr: "Empty reply from server",
			want:   "服务器返回空响应（连接被对端中断）",
		},
		{
			name:   "DNS 失败",
			code:   6,
			stderr: "Could not resolve host: example.com",
			want:   "无法解析主机名（DNS 失败）",
		},
		{
			name:   "连接被拒",
			code:   7,
			stderr: "Failed to connect to 127.0.0.1 port 9999: Connection refused",
			want:   "连不上目标（连接被拒）",
		},
		{
			name:   "超时",
			code:   28,
			stderr: "Operation timed out after 12000 milliseconds",
			want:   "超时",
		},
		{
			name:   "未知码",
			code:   999,
			stderr: "",
			want:   "curl 退出码 999",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := curlExitText(c.code, c.stderr); got != c.want {
				t.Errorf("curlExitText(%d, ...) = %q\n期望 %q", c.code, got, c.want)
			}
		})
	}
}

// TestRevokeVsHandshake 验证两种 35 能被正确区分。
//
// 这是本次修复的核心：同样退出码 35，靠 stderr 原文分岔。
func TestRevokeVsHandshake(t *testing.T) {
	revoke := curlResult{
		Code:   0,
		Err:    "证书吊销检查失败（加 --ssl-no-revoke 可绕过）",
		Stderr: "schannel: next InitializeSecurityContext failed: CRYPT_E_REVOCATION_OFFLINE (0x80092013) - 由于吊销服务器已脱机",
	}
	stall := curlResult{
		Code:   0,
		Err:    "TLS 握手无响应 —— 隧道通了但对端没回握手",
		Stderr: "* CONNECT tunnel established, response 200\n* schannel: failed to receive handshake, SSL/TLS connection failed",
	}

	if !isRevokeFailure(revoke) {
		t.Error("CRYPT_E 那条应当被判为吊销问题")
	}
	if isHandshakeStall(revoke) {
		t.Error("CRYPT_E 那条不该被判为握手无响应")
	}
	if isRevokeFailure(stall) {
		t.Error("握手无响应那条不该被判为吊销问题")
	}
	if !isHandshakeStall(stall) {
		t.Error("握手无响应那条应当被识别出来")
	}

	// 归因文案要能体现差异
	if got := summarizErrShort(stall); !strings.Contains(got, "节点") {
		t.Errorf("握手无响应应归因于节点，实际 %q", got)
	}
	if got := summarizErrShort(revoke); !strings.Contains(got, "CRYPT_E") {
		t.Errorf("吊销问题应提到 CRYPT_E，实际 %q", got)
	}
}

func TestReadableErr(t *testing.T) {
	// 有 stderr 证据时按证据翻译
	got := readableErr(fmt.Errorf("exit status 35"),
		"schannel: CRYPT_E_REVOCATION_OFFLINE (0x80092013)")
	if !strings.Contains(got, "吊销") {
		t.Errorf("应当识别为吊销问题，实际 %q", got)
	}

	// 没有 curl 说明时翻译退出码：跑一条必定失败的命令拿到真的 ExitError
	cmd := exec.Command(fakeExitCmd(), fakeExitArgs()...)
	err := cmd.Run()
	if err == nil {
		t.Skip("本平台无法造出失败命令，跳过")
	}
	got2 := readableErr(err, "")
	if got2 == "" {
		t.Error("readableErr 不该返回空")
	}
	// 关键是别把 "exit status 3" 原样丢给界面
	if strings.HasPrefix(got2, "exit status") {
		t.Errorf("readableErr 应当翻译退出码而不是原样返回，实际 %q", got2)
	}
	t.Logf("退出码翻译结果: %q", got2)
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

// TestSummarizeNodeIssueFirst 验证"节点问题"排在总评最前。
//
// 理由：它最需要用户采取行动（换节点），而其他失败多是环境固有的。
func TestSummarizeNodeIssueFirst(t *testing.T) {
	checks := []Check{
		{Key: "schannel", Title: "吊销检查", Level: LevelFail},
		{Key: "verdict", Title: "问题定位", Level: LevelFail,
			Headline: "节点对 GitHub 有问题：走代理不通，直连反而通"},
	}
	got := summarize(checks)
	if !strings.Contains(got, "节点") {
		t.Errorf("节点问题应当排在总评最前，实际 %q", got)
	}
	if strings.Contains(got, "吊销") {
		t.Errorf("有节点问题时不该优先报别的，实际 %q", got)
	}
}

func TestMin(t *testing.T) {
	if min(3*time.Second, 5*time.Second) != 3*time.Second {
		t.Error("min 应返回较小的那个")
	}
	if min(5*time.Second, 3*time.Second) != 3*time.Second {
		t.Error("min 与参数顺序无关")
	}
}
