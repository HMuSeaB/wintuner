package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseIndex(t *testing.T) {
	idx := "\n# 系统工具索引\n\n最后更新：2026-10-04\n\n---\n\n" +
		"### wintuner.exe（双击运行）—— 主要用这个\n\n" +
		"- **干什么**：一个界面管四类开关 + 诊断\n" +
		"  第二行应当被忽略\n" +
		"- **什么时候用**：觉得开机慢\n\n" +
		"### 网络诊断.bat（双击运行）\n\n" +
		"- **干什么**：查清网络到底怎么了。六步走：\n\n" +
		"### 深信服开关\\\n\n" +
		"- **干什么**：把深信服的 Winsock NSP 改名\n"

	out := map[string]string{}
	parseIndex(idx, out)

	want := map[string]string{
		"wintuner": "一个界面管四类开关 + 诊断",
		"网络诊断":     "查清网络到底怎么了。六步走：",
		"深信服开关":    "把深信服的 Winsock NSP 改名",
	}
	for k, v := range want {
		if got := out[k]; got != v {
			t.Errorf("解析 %q 的说明 = %q, 期望 %q", k, got, v)
		}
	}
	if len(out) != len(want) {
		t.Errorf("解析到 %d 条，期望 %d 条: %v", len(out), len(want), out)
	}
}

func TestListRealDir(t *testing.T) {
	root := t.TempDir()

	files := map[string]string{
		"网络诊断.bat": "@echo off",
		"扫启动项.ps1":  "# ps1",
		"索引.md":     "### 网络诊断.bat\n\n- **干什么**：查网络\n",
		"说明.txt":    "hello",
		"数据.json":   "{}",
		"忽略我.zip":   "PK",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 子目录
	sub := filepath.Join(root, "深信服开关")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "1-关闭.bat"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 隐藏目录应被跳过
	hidden := filepath.Join(root, ".git")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hidden, "config.bat"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := List(root)

	if res.Root != root {
		t.Errorf("Root = %q, 期望 %q", res.Root, root)
	}

	byName := map[string]Item{}
	for _, it := range res.Items {
		byName[it.Name] = it
	}

	// .zip 不应出现
	for _, it := range res.Items {
		if strings.HasSuffix(it.File, ".zip") {
			t.Errorf("不该收录 .zip：%s", it.File)
		}
		if it.File == "config.bat" {
			t.Errorf("不该收录隐藏目录里的文件")
		}
	}

	// 子目录工具要带上组名前缀
	if _, ok := byName["深信服开关 / 1-关闭"]; !ok {
		t.Errorf("子目录工具未被收录或命名不符，现有: %v", keys(byName))
	}

	// 可运行的排前面
	if len(res.Items) > 0 && !res.Items[0].Runnable {
		t.Errorf("首个条目应当是可运行的，实际 Kind=%s", res.Items[0].Kind)
	}

	// doc 类不可运行
	if it, ok := byName["索引"]; ok {
		if it.Runnable {
			t.Error("索引.md 不该被标为可运行")
		}
	} else {
		t.Errorf("索引.md 未被收录，现有: %v", keys(byName))
	}

	// 索引里的说明要覆盖内置兜底
	if it, ok := byName["网络诊断"]; ok {
		if it.Summary != "查网络" {
			t.Errorf("说明应取自索引，实际 %q", it.Summary)
		}
	}

	// 子目录条目要带上 Group
	if it, ok := byName["深信服开关 / 1-关闭"]; ok {
		if it.Group != "深信服开关" {
			t.Errorf("Group 应为「深信服开关」，实际 %q", it.Group)
		}
	}
}

// TestGroupNoteFillsSubdirItems 验证目录级说明会投给目录内的脚本。
//
// 索引里「深信服开关\」是一条目录级条目，目录内的脚本没有独立说明，
// 应当继承它，并标出这一半是"关"还是"开"。
func TestGroupNoteFillsSubdirItems(t *testing.T) {
	root := t.TempDir()

	idx := "### 深信服开关\\\n\n- **干什么**：把深信服的 NSP 改名\n"
	if err := os.WriteFile(filepath.Join(root, "索引.md"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}

	sub := filepath.Join(root, "深信服开关")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1-关闭深信服注入.bat", "2-恢复深信服注入.bat"} {
		if err := os.WriteFile(filepath.Join(sub, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res := List(root)
	byName := map[string]Item{}
	for _, it := range res.Items {
		byName[it.Name] = it
	}

	off, ok := byName["深信服开关 / 1-关闭深信服注入"]
	if !ok {
		t.Fatalf("未找到关闭脚本，现有: %v", keys(byName))
	}
	if !strings.Contains(off.Summary, "NSP") {
		t.Errorf("应当继承目录说明，实际 %q", off.Summary)
	}
	if !strings.Contains(off.Summary, "关") {
		t.Errorf("应当标出这是「关」的那一半，实际 %q", off.Summary)
	}

	on, ok := byName["深信服开关 / 2-恢复深信服注入"]
	if !ok {
		t.Fatalf("未找到恢复脚本")
	}
	if !strings.Contains(on.Summary, "开") {
		t.Errorf("应当标出这是「开」的那一半，实际 %q", on.Summary)
	}
}

// TestDocInGroupDoesNotInheritGroupNote 验证记录类文件不会继承目录级说明。
//
// 反例：目录说明是「删掉云同步图标角标」，而目录里有个
// 「0-原始角标清单.txt」只是记录。如果把目录说明安在它头上，
// 用户会以为点它就会删角标——那是个危险误解。
func TestDocInGroupDoesNotInheritGroupNote(t *testing.T) {
	root := t.TempDir()

	idx := "### 角标开关\\\n\n- **干什么**：删掉 Explorer 里的云同步图标角标\n"
	if err := os.WriteFile(filepath.Join(root, "索引.md"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}

	sub := filepath.Join(root, "角标开关")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"1-禁用角标.reg":  "x",
		"0-原始清单.txt":  "记录",
	}
	for n, body := range files {
		if err := os.WriteFile(filepath.Join(sub, n), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res := List(root)
	byName := map[string]Item{}
	for _, it := range res.Items {
		byName[it.Name] = it
	}

	// .reg 要继承目录说明
	reg := byName["角标开关 / 1-禁用角标"]
	if !strings.Contains(reg.Summary, "云同步图标角标") {
		t.Errorf(".reg 应当继承目录说明，实际 %q", reg.Summary)
	}

	// .txt 不该继承
	doc := byName["角标开关 / 0-原始清单"]
	if strings.Contains(doc.Summary, "删掉") {
		t.Errorf(".txt 不该继承「删掉角标」这类动作说明，实际 %q", doc.Summary)
	}
	if doc.Summary == "" {
		t.Error(".txt 应当有一句中性说明，而不是留空")
	}
	if doc.Runnable {
		t.Error(".txt 不该被标为可运行")
	}
}

// TestMarkCompanions 验证同名 .ps1 被标为配套脚本，而不是被删掉。
func TestMarkCompanions(t *testing.T) {
	root := t.TempDir()
	// 一对同名的 bat + ps1
	for _, n := range []string{"网络诊断.bat", "网络诊断.ps1", "只有脚本.ps1"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res := List(root)
	byFile := map[string]Item{}
	for _, it := range res.Items {
		byFile[it.File] = it
	}

	if !byFile["网络诊断.ps1"].Companion {
		t.Error("同名 .ps1 应当被标为配套脚本")
	}
	if byFile["网络诊断.bat"].Companion {
		t.Error(".bat 不该被标为配套")
	}
	if byFile["只有脚本.ps1"].Companion {
		t.Error("没有同名 .bat 的 .ps1 不该被标为配套")
	}

	// 配套脚本要排在主脚本之后
	var batIdx, ps1Idx = -1, -1
	for i, it := range res.Items {
		if it.File == "网络诊断.bat" {
			batIdx = i
		}
		if it.File == "网络诊断.ps1" {
			ps1Idx = i
		}
	}
	if batIdx < 0 || ps1Idx < 0 || batIdx > ps1Idx {
		t.Errorf("主脚本应排在配套脚本之前，bat=%d ps1=%d", batIdx, ps1Idx)
	}

	// 两个都要保留——配套脚本不隐藏
	if _, ok := byFile["网络诊断.ps1"]; !ok {
		t.Error("配套脚本不应被过滤掉")
	}
}

func TestListMissingDir(t *testing.T) {
	res := List(filepath.Join(t.TempDir(), "不存在的目录"))
	if len(res.Items) != 0 {
		t.Errorf("目录不存在时不该有结果，实际 %d 条", len(res.Items))
	}
	if len(res.Warnings) == 0 {
		t.Error("目录不存在时应当给出提示，而不是静默返回空")
	}
}

func TestBuildItemDefaults(t *testing.T) {
	dir := t.TempDir()
	bat := filepath.Join(dir, "网络诊断.bat")
	if err := os.WriteFile(bat, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	it := buildItem(dir, "网络诊断.bat", "")
	if it == nil {
		t.Fatal("应当识别 .bat")
	}
	if !it.Runnable {
		t.Error(".bat 应当可运行")
	}
	if it.Summary == "" {
		t.Error("应当有内置兜底说明")
	}

	reg := filepath.Join(dir, "2-禁用.reg")
	if err := os.WriteFile(reg, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rit := buildItem(dir, "2-禁用.reg", "")
	if rit == nil {
		t.Fatal("应当识别 .reg")
	}
	if !rit.Runnable {
		t.Error(".reg 应当可运行")
	}
	if rit.Warning == "" {
		t.Error(".reg 应当带上「会改注册表」的提醒")
	}

	if got := buildItem(dir, "a.zip", ""); got != nil {
		t.Error(".zip 不该被识别为工具")
	}
}

func keys(m map[string]Item) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
