//go:build windows

package main

import (
	"strings"
	"testing"
)

func TestHomeRoutePresetLabelsDistinct(t *testing.T) {
	cases := []struct {
		mode string
		want string
	}{
		{modeBypass, tr("绕过大陆")},
		{modeBlacklist, tr("黑名单")},
		{modeCustom, tr("自定义")},
		{modeGlobal, tr("全局")},
		{modeDirect, tr("直连")},
	}
	for _, c := range cases {
		if got := presetLabel(c.mode); got != c.want {
			t.Errorf("presetLabel(%q) = %q, want %q", c.mode, got, c.want)
		}
	}
}

func TestPickFamilyTriggersHotSwitchWhenConnected(t *testing.T) {
	src := readSourceFile(t, "gui_native_windows.go")
	idx := strings.Index(src, `case strings.HasPrefix(id, "pickfamily:"):`)
	if idx < 0 {
		t.Fatal("pickfamily handler not found")
	}
	block := src[idx:]
	if end := strings.Index(block, "\n\tcase "); end > 0 {
		block = block[:end]
	}
	if !strings.Contains(block, "u.doSwitch()") {
		t.Fatal("pickfamily handler must call u.doSwitch() when already connected")
	}
}
