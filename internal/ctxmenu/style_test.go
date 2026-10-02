package ctxmenu

import (
	"runtime"
	"testing"
)

// TestReadStyleReflectsRealState 确认能正确读出当前样式。
func TestReadStyleReflectsRealState(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}
	st, err := ReadStyle()
	if err != nil {
		t.Fatalf("ReadStyle: %v", err)
	}
	t.Logf("当前=%s  classic=%v  HKCU=%v  HKLM=%v",
		st.Current, st.Classic, st.HKCU, st.HKLM)

	if st.Classic != (st.HKCU || st.HKLM) {
		t.Errorf("Classic(%v) 与 HKCU(%v)/HKLM(%v) 的逻辑不自洽",
			st.Classic, st.HKCU, st.HKLM)
	}
	if st.Classic && st.Current != StyleClassic {
		t.Error("Classic 为 true 但 Current 不是 classic")
	}
	if !st.Classic && st.Current != StyleDefault {
		t.Error("Classic 为 false 但 Current 不是 default")
	}
}

// TestStyleRoundTrip 验证"切过去→切回来"能回到原样。
//
// 这是在真实注册表上做的往返。开始前先记下原状，结束时必须恢复——
// 测试不该在用户机器上留下痕迹。
func TestStyleRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}

	before, err := ReadStyle()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("原状: classic=%v HKCU=%v HKLM=%v", before.Classic, before.HKCU, before.HKLM)

	// 只动 HKCU——不需要管理员，也影响不到别的用户。
	defer func() {
		if err := SetStyle(before.Current, false); err != nil {
			t.Errorf("恢复原状失败: %v", err)
			return
		}
		after, _ := ReadStyle()
		if after.Classic != before.Classic {
			t.Errorf("恢复后状态不一致：原来 classic=%v，现在 %v", before.Classic, after.Classic)
		} else {
			t.Log("✓ 已恢复到测试前的状态")
		}
	}()

	// 切到旧版
	if err := SetStyle(StyleClassic, false); err != nil {
		t.Fatalf("切到旧版失败: %v", err)
	}
	on, _ := ReadStyle()
	if !on.Classic || !on.HKCU {
		t.Errorf("切到旧版后：classic=%v HKCU=%v（都应为 true）", on.Classic, on.HKCU)
	} else {
		t.Log("✓ 已切到旧版完整菜单")
	}

	// 切回默认
	if err := SetStyle(StyleDefault, false); err != nil {
		t.Fatalf("切回默认失败: %v", err)
	}
	off, _ := ReadStyle()
	if off.Classic {
		t.Errorf("切回默认后仍是 classic=%v", off.Classic)
	} else {
		t.Log("✓ 已切回 Win11 默认菜单")
	}
}
