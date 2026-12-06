//go:build windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var user32 = windows.NewLazySystemDLL("user32.dll")

// InfoBox 弹信息提示框。
func InfoBox(title, msg string) {
	msgBox(title, msg, 0x40 /* MB_ICONINFORMATION */)
}

// Notify 弹信息提示框。
//
// ⚠ Windows 上是**模态**对话框：会阻塞调用线程直到用户点掉。调用方必须把它放在
// 独立 goroutine 里、且晚于托盘创建（见 systray.Actions.Ready），否则会卡在托盘
// 创建之前，双击 exe 表现为「点了没反应」。
// 这里保留是为了给平台 API 一个统一入口（macOS/其它平台本身就是非阻塞的）。
func Notify(title, msg string) { InfoBox(title, msg) }

// AskYesNo 弹"是/否"框，true=是。
func AskYesNo(title, msg string) bool {
	return msgBox(title, msg, 0x24 /* MB_YESNO|MB_ICONQUESTION */) == 6 /* IDYES */
}

func msgBox(title, msg string, flags uintptr) uintptr {
	proc := user32.NewProc("MessageBoxW")
	caption, _ := syscall.UTF16PtrFromString(title)
	text, _ := syscall.UTF16PtrFromString(msg)
	// MB_TOPMOST(0x40000) + MB_SETFOREGROUND(0x10000)：置顶并抢前台。
	// ⚠️ 不要加 MB_DEFAULT_DESKTOP_ONLY(0x20000)：那是「在缺省桌面窗口站上代建」的服务端语义，
	// 不是定位开关 —— 实测弹窗会落到屏幕右下角、半屏在屏外，且在非缺省桌面下（锁屏 / RDP / UAC）
	// 永不返回，调用它的那个 goroutine 会被永久阻塞（退出无反应 / 启动提示挡住托盘创建）。
	res, _, _ := proc.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(caption)), flags|0x40000|0x10000)
	return res
}

// ---------------------------------------------------------------------------
// 浏览器
// ---------------------------------------------------------------------------

// 本 fork 说明：CodeArts 授权走「无痕窗口 + 用户点授权」（internal/app/app.go 调
// DefaultBrowserIncognito/LaunchIncognito），故上游 1e25be4 的死代码清理在本分支不适用，
// 这组函数必须保留；否则 internal/app 编译失败。
var browserSpecs = []struct {
	progID string
	exe    string
	flag   string
}{
	{"ChromeHTML", "chrome.exe", "--incognito"},
	{"MSEdgeHTM", "msedge.exe", "--inprivate"},
	{"EdgeChromiumHTM", "msedge.exe", "--inprivate"},
	{"FirefoxURL", "firefox.exe", "-private-window"},
}

// DefaultBrowserIncognito 探测默认浏览器的无痕启动方式。
func DefaultBrowserIncognito() (exePath, flag string, ok bool) {
	pid := defaultProgID()
	for _, b := range browserSpecs {
		if pid == "" || strings.EqualFold(pid, b.progID) {
			if p := findBrowserExe(b.exe); p != "" {
				return p, b.flag, true
			}
		}
	}
	for _, b := range browserSpecs {
		if p := findBrowserExe(b.exe); p != "" {
			return p, b.flag, true
		}
	}
	return "", "", false
}

func defaultProgID() string {
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\Shell\Associations\UrlAssociations\http\UserChoice`,
		registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue("ProgId")
	if err != nil {
		return ""
	}
	return v
}

func findBrowserExe(exe string) string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\`+exe,
		registry.QUERY_VALUE)
	if err == nil {
		v, _, err2 := k.GetStringValue("")
		k.Close()
		if err2 == nil && v != "" && fileExists(v) {
			return v
		}
	}
	rel := map[string][]string{
		"chrome.exe":  {"Google", "Chrome", "Application", "chrome.exe"},
		"msedge.exe":  {"Microsoft", "Edge", "Application", "msedge.exe"},
		"firefox.exe": {"Mozilla", "Firefox", "firefox.exe"},
	}[exe]
	for _, base := range []string{
		os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData"),
	} {
		if base == "" || rel == nil {
			continue
		}
		cand := filepath.Join(append([]string{base}, rel...)...)
		if fileExists(cand) {
			return cand
		}
	}
	return ""
}

// LaunchIncognito 以无痕模式启动浏览器打开 url。
func LaunchIncognito(exe, flag, url string) error {
	cmd := exec.Command(exe, flag, url)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// OpenURL 用系统默认方式打开 URL。
func OpenURL(url string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}

// ---------------------------------------------------------------------------
// 开机自启（注册表 Run 键）
// ---------------------------------------------------------------------------

const autostartKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const autostartValue = "wild-view"

// autostartKeyFor 测试注入点：空 = 生产 Run 键；非空时读写该键（测试用临时键，
// 避免在单测里改用户的开机自启）。生产不得设置。
var autostartKeyFor string

func autostartKeyName() string {
	if autostartKeyFor != "" {
		return autostartKeyFor
	}
	return autostartKey
}

// legacyAutostartValue 改名前的 Run 键值名。旧实例（含已把该值指向本 exe 的部署）
// 仍留着 `wild-work`；只写新名会让面板显示「未开启自启」，且开机被两条 Run 项各拉起一次。
// 故读写两侧都处理旧值：开启时删旧写新，关闭时两个都删。
const legacyAutostartValue = "wild-work"

// SetAutostart 设置/取消当前 exe 的开机自启。
func SetAutostart(on bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyName(), registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		for _, name := range []string{autostartValue, legacyAutostartValue} {
			if err := k.DeleteValue(name); err != nil && err != registry.ErrNotExist {
				return err
			}
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := k.SetStringValue(autostartValue, `"`+exe+`" --autostart`); err != nil {
		return err
	}
	// 迁移旧名：删除失败不阻断（可能本来就没有）。
	_ = k.DeleteValue(legacyAutostartValue)
	return nil
}

// AutostartEnabled 查询当前 exe 是否已设置开机自启（新名或旧名任一指向本 exe 即算）。
func AutostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyName(), registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	exe, exeErr := os.Executable()
	for _, name := range []string{autostartValue, legacyAutostartValue} {
		v, _, err := k.GetStringValue(name)
		if err != nil || v == "" {
			continue
		}
		if exeErr != nil {
			return true
		}
		if strings.HasPrefix(v, `"`+exe+`"`) {
			return true
		}
	}
	return false
}

// OpenWithTextEditor 用记事本打开文件。
func OpenWithTextEditor(path string) error {
	cmd := exec.Command("notepad.exe", path)
	return cmd.Start()
}
