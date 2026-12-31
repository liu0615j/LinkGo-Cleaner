//go:build windows

package main

import (
	"bytes"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

// hideConsole 让子进程不弹黑色控制台窗口。
func hideConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

// fatalBox 双击启动失败时弹中文提示（无控制台窗口也不能静默失败）。
func fatalBox(msg string) {
	user32 := syscall.NewLazyDLL("user32.dll")
	messageBox := user32.NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(AppName)
	m, _ := syscall.UTF16PtrFromString(msg)
	messageBox.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x00000010) // MB_ICONERROR
}

// pickFolder 用 Windows 自带的文件夹选择窗口让用户选要扫描的文件夹。
// 说明文字用字符编码拼，避免 PowerShell 5.1 读中文脚本乱码。
func pickFolder() (string, error) {
	desc := charCodes("选择要扫描的文件夹")
	script := "Add-Type -AssemblyName System.Windows.Forms; " +
		"$d = New-Object System.Windows.Forms.FolderBrowserDialog; " +
		"$d.Description = -join ([char[]](" + desc + ")); " +
		"$d.ShowNewFolderButton = $false; " +
		"if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.SelectedPath) }"
	cmd := exec.Command("powershell", "-NoProfile", "-STA", "-Command", script)
	hideConsole(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func charCodes(s string) string {
	parts := make([]string, 0, len(s))
	for _, r := range s {
		parts = append(parts, itoa(int(r)))
	}
	return strings.Join(parts, ",")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// knownFolderPaths 问 Windows 要下载/桌面/文档/图片/视频的真实位置
// （这些文件夹可能被挪到 D 盘或 OneDrive，不能只拼用户目录）。
func knownFolderPaths() map[string]string {
	script := "[Console]::Out.WriteLine([Environment]::GetFolderPath('UserProfile'));" +
		"[Console]::Out.WriteLine([Environment]::GetFolderPath('Desktop'));" +
		"[Console]::Out.WriteLine([Environment]::GetFolderPath('MyDocuments'));" +
		"[Console]::Out.WriteLine([Environment]::GetFolderPath('MyPictures'));" +
		"[Console]::Out.WriteLine([Environment]::GetFolderPath('MyVideos'))"
	cmd := exec.Command("powershell", "-NoProfile", "-Command", script)
	hideConsole(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\n")
	keys := []string{"home", "desktop", "documents", "pictures", "videos"}
	result := map[string]string{}
	for i, k := range keys {
		if i < len(lines) {
			if p := strings.TrimSpace(lines[i]); p != "" {
				result[k] = p
			}
		}
	}
	// 「下载」没有对应的 GetFolderPath 枚举，按用户目录拼（绝大多数情况对，
	// 不对时面板还有自选路径兜底）。
	if home := result["home"]; home != "" {
		result["downloads"] = home + `\Downloads`
	}
	return result
}

// shellOpen 用 Windows 的 ShellExecute 打开文件夹或网址。
func shellOpen(target string) {
	shell32 := syscall.NewLazyDLL("shell32.dll")
	shellExecute := shell32.NewProc("ShellExecuteW")
	verb, _ := syscall.UTF16PtrFromString("open")
	file, _ := syscall.UTF16PtrFromString(target)
	shellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)), 0, 0, 1) // SW_SHOWNORMAL
}

func openURL(url string)    { shellOpen(url) }
func openFolder(dir string) { shellOpen(dir) }
