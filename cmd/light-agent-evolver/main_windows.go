package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	bundledAddress  = "127.0.0.1:18431"
	evolverAddress  = "127.0.0.1:18432"
	databaseAddress = "127.0.0.1:18433"
	noWindow        = 0x08000000
)

func main() {
	if err := launch(); err != nil {
		message, _ := syscall.UTF16PtrFromString(err.Error())
		caption, _ := syscall.UTF16PtrFromString("Light Agent Evolver")
		syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0,
			uintptr(unsafe.Pointer(message)), uintptr(unsafe.Pointer(caption)), 0x10)
		os.Exit(1)
	}
}

func launch() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	app := filepath.Dir(executable)
	data, err := dataDirectory()
	if err != nil {
		return err
	}
	lockPath, err := syscall.UTF16PtrFromString(filepath.Join(data, "launcher.lock"))
	if err != nil {
		return err
	}
	lock, err := syscall.CreateFile(lockPath, syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return fmt.Errorf("无法锁定此安装的数据目录。请确认 Light Agent Evolver 是否已经打开。\n%s", data)
	}
	defer syscall.CloseHandle(lock)
	target, err := resolveDesktop(app, os.Getenv("LIGHT_AGENT_EVOLVER_DATA_DIR") != "", os.Args[1:])
	if err != nil {
		return err
	}
	desktopAddress := target.address
	for _, address := range []string{desktopAddress, evolverAddress} {
		if err := freePort(address); err != nil {
			if target.shared && address == desktopAddress {
				return fmt.Errorf("请先退出独立版 Light Agent，再启动 Evolver。两个入口使用同一份数据。%w", err)
			}
			return err
		}
	}
	log, err := os.OpenFile(filepath.Join(data, "startup.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	logPath := log.Name()
	fmt.Fprintf(log, "\n[%s] Light Agent Evolver\n", time.Now().Format(time.RFC3339))

	pg, err := postgresPath(filepath.Join(app, "postgres", "bin"))
	if err != nil {
		return err
	}
	pgRoot, err := postgresPath(data)
	if err != nil {
		return err
	}
	pgdata := filepath.Join(pgRoot, "postgres")
	password, err := databasePassword(data)
	if err != nil {
		return fmt.Errorf("无法读取本地数据库凭据。\n%w", err)
	}
	pgEnv := managedEnv(os.Environ(), "PG")
	stopDB, err := startDatabase(pg, pgdata, password, pgEnv, log)
	if err != nil {
		return fmt.Errorf("本地 PostgreSQL 启动失败。请查看日志。\n%s\n%w", logPath, err)
	}
	defer stopDB()

	clean := managedEnv(os.Environ(), "DATABASE_URL", "EVOLVER_", "LIGHT_AGENT_", "PG")
	evolverEnv := append(append([]string(nil), clean...),
		"DATABASE_URL=postgres://evolver:"+password+"@"+databaseAddress+"/postgres?sslmode=disable",
		"EVOLVER_LISTEN="+evolverAddress, "LIGHT_AGENT_URL=http://"+desktopAddress,
		"EVOLVER_SOURCE_STARTUP_GRACE=30s",
		"LIGHT_AGENT_SOURCE="+target.source, "EVOLVER_DAILY_RECORD_DIR="+filepath.Join(data, "daily-records"))
	for _, name := range []string{"EVOLVER_AUTO_LOCAL_RETRY", "EVOLVER_RELEASE_SEED", "EVOLVER_RELEASE_TOKEN",
		"EVOLVER_EVIDENCE_TOKEN", "EVOLVER_WORKFLOW_TRAINING_TOKEN", "EVOLVER_WORKFLOW_HOLDOUT_TOKEN", "LIGHT_AGENT_TOKEN"} {
		if value, ok := os.LookupEnv(name); ok {
			evolverEnv = append(evolverEnv, name+"="+value)
		}
	}
	verifyRetry := len(os.Args) == 2 && os.Args[1] == "--verify-file-retry"
	evolverEnv, retry, err := prepareRetry(data, verifyRetry, evolverEnv)
	if err != nil {
		return err
	}
	if retry == nil && !verifyRetry {
		evolverEnv, retry, err = armRetryButton(evolverEnv)
		if err != nil {
			return err
		}
	}
	evolver := hiddenCommand(filepath.Join(app, "agent-evolver.exe"), evolverEnv, log)
	if err := evolver.Start(); err != nil {
		return fmt.Errorf("无法启动 Evolver。\n%w", err)
	}
	defer func() {
		_ = evolver.Process.Kill()
		_ = evolver.Wait()
	}()
	if err := waitHealthy("http://" + evolverAddress + "/health"); err != nil {
		return fmt.Errorf("Evolver 未能连接本地数据库。请查看日志。\n%s\n%w", logPath, err)
	}

	desktop := exec.Command(filepath.Join(target.dir, "light-agent-desktop.exe"))
	desktop.Dir = target.dir
	desktop.Env = append(clean,
		"LIGHT_AGENT_EVOLVER_STATUS_URL=http://"+evolverAddress,
		"LIGHT_AGENT_EVOLVER_RETRY_URL=http://"+evolverAddress)
	if !target.shared {
		desktop.Env = append(desktop.Env, "LIGHT_AGENT_BUNDLE_DATA="+data)
	}
	fmt.Fprintf(log, "Light Agent source=%s address=%s\n", target.source, target.address)
	if os.Getenv("EVOLVER_WORKFLOW_TRAINING_TOKEN") != "" && os.Getenv("EVOLVER_WORKFLOW_HOLDOUT_TOKEN") != "" {
		desktop.Env = append(desktop.Env, "LIGHT_AGENT_EVOLVER_WORKFLOW_URL=http://"+evolverAddress)
	}
	if verifyRetry {
		if err := desktop.Start(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		checkErr := waitHealthy("http://" + desktopAddress + "/")
		if checkErr == nil {
			checkErr = retry.verify(ctx, "http://"+evolverAddress, data)
		}
		if checkErr != nil {
			message, _ := syscall.UTF16PtrFromString("未切换文件读取策略。" + checkErr.Error())
			syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(message)), 0, 0x30)
		}
		return desktop.Wait()
	}
	if retry != nil {
		return runWithRetryButton(desktop, retry, data)
	}
	if err := desktop.Run(); err != nil {
		return fmt.Errorf("Light Agent 桌面未能打开。请查看启动日志。\n%s\n%w", logPath, err)
	}
	return nil
}

func dataDirectory() (string, error) {
	data := os.Getenv("LIGHT_AGENT_EVOLVER_DATA_DIR")
	if data == "" {
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			return "", errors.New("未找到当前用户的 LOCALAPPDATA 目录")
		}
		data = filepath.Join(local, "LightAgentEvolverData")
	}
	if !filepath.IsAbs(data) {
		return "", errors.New("Light Agent Evolver 的数据目录必须是绝对路径")
	}
	for _, child := range []string{"workspace", "light-agent", "daily-records"} {
		if err := os.MkdirAll(filepath.Join(data, child), 0700); err != nil {
			return "", err
		}
	}
	return filepath.Clean(data), nil
}

func asciiPath(path string) bool {
	for _, ch := range path {
		if ch > 127 {
			return false
		}
	}
	return true
}

// The Windows PostgreSQL distribution passes installation paths through its
// locale while initializing UTF-8 databases. Use an ASCII alias only for its
// subprocess arguments, leaving the actual install and user paths intact.
func postgresPath(path string) (string, error) {
	if asciiPath(path) {
		return path, nil
	}
	input, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	shortPath := syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW")
	size, _, _ := shortPath.Call(uintptr(unsafe.Pointer(input)), 0, 0)
	if size > 0 && size < 32768 {
		output := make([]uint16, size)
		used, _, _ := shortPath.Call(uintptr(unsafe.Pointer(input)), uintptr(unsafe.Pointer(&output[0])), size)
		if used > 0 && used < size {
			alias := syscall.UTF16ToString(output)
			if asciiPath(alias) {
				return alias, nil
			}
		}
	}
	return "", fmt.Errorf("PostgreSQL 无法使用此路径。请使用英文路径安装，或将 LIGHT_AGENT_EVOLVER_DATA_DIR 设置为英文绝对路径。\n%s", path)
}

func databasePassword(data string) (string, error) {
	name := filepath.Join(data, "database-password")
	stored, err := os.ReadFile(name)
	if err == nil {
		value := strings.TrimSpace(string(stored))
		decoded, err := hex.DecodeString(value)
		if err != nil || len(decoded) != 32 {
			return "", errors.New("本地数据库密码文件格式错误")
		}
		return value, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(data, "postgres", "PG_VERSION")); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("已有数据库缺少密码文件。请从同一备份恢复该文件。")
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	value := hex.EncodeToString(random[:])
	temp, err := os.CreateTemp(data, "database-password-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(temp.Name())
	_, err = fmt.Fprintln(temp, value)
	if err := errors.Join(err, temp.Sync(), temp.Close()); err != nil {
		return "", err
	}
	return value, os.Rename(temp.Name(), name)
}

func managedEnv(env []string, prefixes ...string) []string {
	clean := make([]string, 0, len(env))
	for _, field := range env {
		name, _, _ := strings.Cut(field, "=")
		name = strings.ToUpper(name)
		skip := false
		for _, prefix := range prefixes {
			if strings.HasPrefix(name, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			clean = append(clean, field)
		}
	}
	return clean
}

func hiddenCommand(path string, env []string, log *os.File, args ...string) *exec.Cmd {
	cmd := exec.Command(path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: noWindow}
	return cmd
}

func freePort(address string) error {
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return fmt.Errorf("本地端口 %s 已被占用。请关闭占用该端口的程序后再启动。", address)
	}
	return listener.Close()
}

func startDatabase(bin, data, password string, env []string, log *os.File) (func(), error) {
	ctl := filepath.Join(bin, "pg_ctl.exe")
	_, err := os.Stat(filepath.Join(data, "PG_VERSION"))
	if errors.Is(err, os.ErrNotExist) {
		provisional, err := os.MkdirTemp(filepath.Dir(data), "postgres-initializing-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(provisional)
		pwfile := filepath.Join(provisional, "password")
		if err := os.WriteFile(pwfile, []byte(password+"\n"), 0600); err != nil {
			return nil, err
		}
		staged := filepath.Join(provisional, "data")
		if err := hiddenCommand(filepath.Join(bin, "initdb.exe"), env, log,
			"-D", staged, "-U", "evolver", "--encoding=UTF8", "--no-locale",
			"--auth=scram-sha-256", "--pwfile", pwfile).Run(); err != nil {
			return nil, err
		}
		if err := os.Rename(staged, data); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	stop := func() {
		_ = hiddenCommand(ctl, env, log, "-D", data, "-w", "-t", "30", "-m", "fast", "stop").Run()
	}
	// Adopt only the database from this installation after an unclean exit.
	if hiddenCommand(ctl, env, log, "-D", data, "status").Run() == nil {
		return stop, nil
	}
	if err := freePort(databaseAddress); err != nil {
		return nil, err
	}
	err = hiddenCommand(ctl, env, log, "-D", data, "-l", filepath.Join(filepath.Dir(data), "postgres.log"),
		"-w", "-t", "35", "-o", "-h 127.0.0.1 -p 18433", "start").Run()
	if err != nil {
		stop()
		return nil, err
	}
	return stop, nil
}

func waitHealthy(url string) error {
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if response, err := client.Do(req); err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
