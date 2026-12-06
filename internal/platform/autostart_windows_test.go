//go:build windows

package platform

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// 自启动键名从 `wild-work` 改名为 `wild-view` 后，旧部署的 Run 项仍指向本 exe。
// 这里用**临时注册表键**验证迁移语义，绝不碰生产 Run 键。

// useTempAutostartKey 建一个临时键并让 package 走它；测试结束整键删除。
func useTempAutostartKey(t *testing.T) string {
	t.Helper()
	key := `Software\Classes\wildview-autostart-test-` + strings.ReplaceAll(t.Name(), "/", "_")
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("建临时键失败：%v", err)
	}
	k.Close()
	autostartKeyFor = key
	t.Cleanup(func() {
		autostartKeyFor = ""
		_ = registry.DeleteKey(registry.CURRENT_USER, key)
	})
	return key
}

func rawAutostart(t *testing.T, key, name string) (string, bool) {
	t.Helper()
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("打开临时键失败：%v", err)
	}
	defer k.Close()
	v, _, err := k.GetStringValue(name)
	if err == registry.ErrNotExist {
		return "", false
	}
	if err != nil {
		t.Fatalf("读 %s 失败：%v", name, err)
	}
	return v, true
}

func writeAutostart(t *testing.T, key, name, val string) {
	t.Helper()
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("打开临时键失败：%v", err)
	}
	defer k.Close()
	if err := k.SetStringValue(name, val); err != nil {
		t.Fatalf("写 %s 失败：%v", name, err)
	}
}

func TestAutostartReadsLegacyValueName(t *testing.T) {
	key := useTempAutostartKey(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// 旧部署形态：只有 legacy 名字，且指向本 exe。
	writeAutostart(t, key, legacyAutostartValue, `"`+exe+`" --autostart`)
	if !AutostartEnabled() {
		t.Fatal("旧名指向本 exe 时应判为已开启自启，否则面板会误报未开启")
	}
}

func TestAutostartIgnoresLegacyOfOtherExe(t *testing.T) {
	key := useTempAutostartKey(t)
	writeAutostart(t, key, legacyAutostartValue, `"D:\other\wild-view.exe" --autostart`)
	if AutostartEnabled() {
		t.Fatal("旧名指向别的 exe 时不得判为已开启")
	}
}

func TestSetAutostartMigratesLegacyName(t *testing.T) {
	key := useTempAutostartKey(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	writeAutostart(t, key, legacyAutostartValue, `"`+exe+`" --autostart`)

	if err := SetAutostart(true); err != nil {
		t.Fatalf("SetAutostart(true): %v", err)
	}
	if _, ok := rawAutostart(t, key, autostartValue); !ok {
		t.Fatal("应写入新名")
	}
	if _, ok := rawAutostart(t, key, legacyAutostartValue); ok {
		t.Fatal("旧名必须被清除，否则开机会被两条 Run 项各拉起一次")
	}
}

func TestSetAutostartOffClearsBothNames(t *testing.T) {
	key := useTempAutostartKey(t)
	writeAutostart(t, key, autostartValue, `"C:\a\wild-view.exe" --autostart`)
	writeAutostart(t, key, legacyAutostartValue, `"C:\a\wild-view.exe" --autostart`)

	if err := SetAutostart(false); err != nil {
		t.Fatalf("SetAutostart(false): %v", err)
	}
	if _, ok := rawAutostart(t, key, autostartValue); ok {
		t.Fatal("新名应被删除")
	}
	if _, ok := rawAutostart(t, key, legacyAutostartValue); ok {
		t.Fatal("旧名应一并删除，否则关掉自启后旧项还会拉起进程")
	}
}
