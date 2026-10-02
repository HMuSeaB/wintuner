package ctxmenu

import (
	"runtime"
	"testing"
)

// TestHideShowRoundTrip 验证"隐藏→还原"整条链路真的可用。
//
// 在真实的 OPPO 项上做一次往返：隐藏后必须能读出来，还原后必须
// 回到原样。这是"可逆"这个承诺的实际验证，不是口头保证。
func TestHideShowRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅 Windows")
	}

	items, err := List()
	if err != nil {
		t.Fatal(err)
	}
	// 找一个 HKCU 下的第三方项——HKCU 不需要管理员权限。
	var target *Item
	for i := range items {
		it := items[i]
		if !it.System && it.Enabled && it.Scope == "当前用户" {
			target = &it
			break
		}
	}
	if target == nil {
		t.Skip("没有找到可用于测试的 HKCU 第三方项")
	}
	t.Logf("测试目标: %s（%s）", target.Label, target.ID)

	// 隐藏
	if err := Hide(target.ID); err != nil {
		t.Fatalf("Hide 失败: %v", err)
	}
	after, _ := List()
	found := false
	for _, it := range after {
		if it.ID == target.ID {
			found = true
			if it.Enabled {
				t.Error("隐藏之后仍然显示为启用")
			}
		}
	}
	if !found {
		t.Error("隐藏之后这项从列表里消失了——应该仍然可见（可还原）")
	}
	t.Log("✓ 隐藏成功，且仍在列表中可见")

	// 还原
	if err := Show(target.ID); err != nil {
		t.Fatalf("Show 失败: %v", err)
	}
	final, _ := List()
	for _, it := range final {
		if it.ID == target.ID {
			if !it.Enabled {
				t.Error("还原之后仍显示为已隐藏")
			} else {
				t.Log("✓ 还原成功，状态回到启用")
			}
		}
	}
}
