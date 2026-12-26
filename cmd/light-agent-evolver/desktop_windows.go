package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

type desktopTarget struct {
	dir, address, source string
	shared               bool
}

const lightAgentUninstall = `Software\Microsoft\Windows\CurrentVersion\Uninstall\{2636E16C-C375-4BA7-867B-E6AACE2045F7}_is1`

// Read the per-user installer record. Do not search PATH for a desktop executable.
func installedLightAgent(lookup string) (string, error) {
	subkey, err := syscall.UTF16PtrFromString(lightAgentUninstall)
	if err != nil {
		return "", err
	}
	var key syscall.Handle
	err = syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, subkey, 0, syscall.KEY_READ|syscall.KEY_WOW64_64KEY, &key)
	if err == syscall.ERROR_FILE_NOT_FOUND {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer syscall.RegCloseKey(key)
	field, err := syscall.UTF16PtrFromString(lookup)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, 32768)
	size, kind := uint32(len(buf)*2), uint32(0)
	if err := syscall.RegQueryValueEx(key, field, nil, &kind, (*byte)(unsafe.Pointer(&buf[0])), &size); err != nil {
		return "", err
	}
	if kind != syscall.REG_SZ || size < 2 || size%2 != 0 {
		return "", fmt.Errorf("invalid Light Agent installer field %s", lookup)
	}
	return syscall.UTF16ToString(buf[:size/2]), nil
}

func resolveDesktop(app string, custom bool, args []string) (desktopTarget, error) {
	fallback := desktopTarget{app, bundledAddress, "windows-desktop", false}
	if custom || (len(args) == 1 && args[0] == "--isolated") {
		return fallback, nil
	}
	dir, err := installedLightAgent("InstallLocation")
	if err != nil || dir == "" {
		return fallback, err
	}
	version, err := installedLightAgent("DisplayVersion")
	if err != nil {
		return fallback, err
	}
	return sharedDesktop(dir, version)
}

func sharedDesktop(dir, version string) (desktopTarget, error) {
	var major, minor, patch int
	n, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch)
	if err != nil || n != 3 || major != 3 || minor < 8 {
		return desktopTarget{}, fmt.Errorf("已安装 Light Agent %s。请先升级到 3.8.0 或更高的 3.x 版本，或从开始菜单选择独立数据模式。", version)
	}
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) || filepath.VolumeName(dir) == "" || len(filepath.VolumeName(dir)) != 2 {
		return desktopTarget{}, fmt.Errorf("Light Agent 安装目录必须在本地磁盘上")
	}
	for _, file := range []string{"light-agent.exe", "light-agent-desktop.exe"} {
		st, err := os.Stat(filepath.Join(dir, file))
		if err != nil || !st.Mode().IsRegular() {
			return desktopTarget{}, fmt.Errorf("缺少 %s，请修复 Light Agent 安装", file)
		}
	}
	return desktopTarget{dir, "127.0.0.1:18300", "windows-light-agent", true}, nil
}
