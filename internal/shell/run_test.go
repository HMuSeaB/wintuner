package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsRunnableExt(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{`C:\Tools\网络诊断.bat`, true},
		{`C:\Tools\a.CMD`, true},          // 大小写不敏感
		{`C:\Tools\x.ps1`, true},
		{`C:\Tools\y.reg`, true},
		{`C:\Tools\wintuner.exe`, true},
		{`C:\Tools\索引.md`, false},
		{`C:\Tools\说明.txt`, false},
		{`C:\Tools\data.json`, false},
		{`C:\Tools\无扩展名`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := IsRunnableExt(c.path); got != c.want {
			t.Errorf("IsRunnableExt(%q) = %v, 期望 %v", c.path, got, c.want)
		}
	}
}

func TestWithinAnyRoot(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "子目录")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(sub, "a.bat")
	if err := os.WriteFile(inside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 同目录下的兄弟目录，用来验证前缀匹配不会过于宽松
	sibling := root + "box"
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(sibling, "b.bat")

	cases := []struct {
		name  string
		path  string
		roots []string
		want  bool
	}{
		{"根目录内", inside, []string{root}, true},
		{"根目录自身", root, []string{root}, false}, // 目录本身不算"在其下"
		{"多个根之一", inside, []string{`C:\不存在`, root}, true},
		{"前缀相似但不在其下", siblingFile, []string{root}, false},
		{"空根列表", inside, nil, false},
		{"根列表全为空串", inside, []string{"", "  "}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := withinAnyRoot(c.path, c.roots); got != c.want {
				t.Errorf("withinAnyRoot(%q) = %v, 期望 %v", c.path, got, c.want)
			}
		})
	}
}

func TestRunFileRejects(t *testing.T) {
	dir := t.TempDir()

	// 不支持的类型
	md := filepath.Join(dir, "读我.md")
	if err := os.WriteFile(md, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RunFile(md, nil); err == nil {
		t.Error("应当拒绝执行 .md")
	} else if !strings.Contains(err.Error(), "不支持执行") {
		t.Errorf("错误信息应当说明类型不支持，实际: %v", err)
	}

	// 不在受信任目录下
	other := t.TempDir()
	bat := filepath.Join(other, "x.bat")
	if err := os.WriteFile(bat, []byte("@echo off"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RunFile(bat, []string{dir}); err == nil {
		t.Error("应当拒绝执行受信任目录之外的文件")
	} else if !strings.Contains(err.Error(), "受信任") {
		t.Errorf("错误信息应当说明目录不受信任，实际: %v", err)
	}

	// 不存在的文件
	if err := RunFile(filepath.Join(dir, "不存在.bat"), nil); err == nil {
		t.Error("应当拒绝不存在的文件")
	}

	// 空路径
	if err := RunFile("   ", nil); err == nil {
		t.Error("应当拒绝空路径")
	}
}
