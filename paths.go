package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// resolveDataDir picks the data directory:
//  1. explicit --data-dir / LANROOM_DATA_DIR
//  2. portable lanroom-data/ next to the executable
//  3. OS application data directory if the portable location is not writable
func resolveDataDir(chosen string) (dir string, source string, err error) {
	if chosen != "" {
		abs, err := filepath.Abs(chosen)
		if err != nil {
			return "", "", err
		}
		if err := ensureWritableDir(abs); err != nil {
			return "", "", fmt.Errorf("指定的数据目录不可用：%w", err)
		}
		return abs, "自定义数据目录", nil
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		portable := filepath.Join(filepath.Dir(exe), "lanroom-data")
		if err := ensureWritableDir(portable); err == nil {
			return portable, "便携模式：程序同级目录", nil
		}
	}
	fallback, err := systemDataDir()
	if err != nil {
		return "", "", fmt.Errorf("无法确定默认数据目录：%w", err)
	}
	if err := ensureWritableDir(fallback); err != nil {
		return "", "", fmt.Errorf("默认数据目录不可写：%w", err)
	}
	return fallback, "系统应用数据目录", nil
}

func ensureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".lanroom-write-test-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func systemDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("无法获取用户主目录")
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "LanRoom"), nil
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			return filepath.Join(local, "LanRoom"), nil
		}
		if cfg, err := os.UserConfigDir(); err == nil {
			return filepath.Join(cfg, "LanRoom"), nil
		}
		return filepath.Join(home, "AppData", "Local", "LanRoom"), nil
	default:
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return filepath.Join(xdg, "lanroom"), nil
		}
		return filepath.Join(home, ".local", "share", "lanroom"), nil
	}
}
