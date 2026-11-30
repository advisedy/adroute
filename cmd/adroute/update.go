package main

import (
	a "adroute/internal/adroute"
	"adroute/internal/platform"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const updateDirPrefix = ".adroute-update-"

// Local job metadata is written by the serving process and read by its private
// detached helper. No absolute path or download URL comes from the web client.
type updateJob struct {
	Executable, From, To, OldDigest, NewDigest, Instance, Installation string
	PID, Port                                                          int
}

type webUpdater struct {
	mu       sync.Mutex
	source   releaseSource
	port     int
	instance string
	state    a.UpdateStatus
}

func newWebUpdater(port int, instance string, source releaseSource) *webUpdater {
	return &webUpdater{port: port, instance: instance, source: source}
}

func updateStatusPath() string { return filepath.Join(paths().Run, "web-update.json") }

func readUpdateJSON(path string, dst any) error {
	f, e := platform.OpenFile(path, os.O_RDONLY, 0)
	if e != nil {
		return e
	}
	defer f.Close()
	st, e := f.Stat()
	m, me := platform.Stat(f)
	if e != nil || me != nil || !st.Mode().IsRegular() || m.Nlink != 1 || !platform.PrivateFile(path, st) || st.Size() > 4096 {
		return fmt.Errorf("invalid private update file")
	}
	raw, e := io.ReadAll(io.LimitReader(f, 4097))
	if e != nil {
		return e
	}
	return json.Unmarshal(raw, dst)
}

func (u *webUpdater) Status() a.UpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.statusLocked()
}

func (u *webUpdater) statusLocked() a.UpdateStatus {
	if u.state.Phase != "" && u.state.Phase != "restarting" {
		return u.state
	}
	var out a.UpdateStatus
	if readUpdateJSON(updateStatusPath(), &out) == nil {
		out.Current = version
		if out.Phase == "restarting" {
			if info, err := os.Stat(updateStatusPath()); err == nil && time.Since(info.ModTime()) > 5*time.Minute {
				return a.UpdateStatus{Current: version, Latest: out.Latest, Phase: "error", Message: "上次更新未确认完成；请查看服务日志或重新检查更新。"}
			}
		}
		return out
	}
	if u.state.Phase != "" {
		return u.state
	}
	return a.UpdateStatus{Current: version, Phase: "idle"}
}

func (u *webUpdater) active() bool {
	switch u.statusLocked().Phase {
	case "checking", "downloading", "restarting":
		return true
	default:
		return false
	}
}

func updateConflict(message string) error {
	return &a.AppError{Status: http.StatusConflict, Code: "UPDATE_CONFLICT", Message: message}
}

func (u *webUpdater) Check(ctx context.Context) (a.UpdateStatus, error) {
	u.mu.Lock()
	if u.active() {
		u.mu.Unlock()
		return u.Status(), updateConflict("已有一个更新操作正在进行。")
	}
	u.state = a.UpdateStatus{Current: version, Phase: "checking"}
	u.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	latest, err := u.source.newer(ctx, version)
	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		u.state = a.UpdateStatus{Current: version, Phase: "error", Message: "无法检查 GitHub 正式版本，请检查网络后重试。"}
		return u.state, &a.AppError{Status: http.StatusBadGateway, Code: "UPDATE_CHECK_FAILED", Message: u.state.Message}
	}
	phase := "current"
	if latest != "" {
		phase = "available"
	}
	u.state = a.UpdateStatus{Current: version, Latest: latest, Phase: phase}
	return u.state, nil
}

func (u *webUpdater) Install(target string) (a.UpdateStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.active() {
		return u.state, updateConflict("已有一个更新操作正在进行。")
	}
	if u.state.Phase != "available" || target != u.state.Latest || !newerVersion(target, version) {
		return u.state, updateConflict("请先检查更新，再确认要安装的正式版本。")
	}
	u.state.Phase = "downloading"
	result := u.state
	go u.prepare(target)
	return result, nil
}

func updateName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func (u *webUpdater) prepare(target string) {
	err := u.stage(target)
	if err != nil {
		u.mu.Lock()
		defer u.mu.Unlock()
		startingHelper := u.state.Phase == "restarting"
		u.state = a.UpdateStatus{Current: version, Latest: target, Phase: "error", Message: "没有替换程序。请检查 GitHub 下载、校验和安装目录权限后重试。"}
		if startingHelper {
			_ = writePrivate(updateStatusPath(), u.state)
		}
		fmt.Fprintln(os.Stderr, "Web update prepare:", err)
	}
}

func (u *webUpdater) stage(target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	oldDigest, err := hashUpdateBinary(exe)
	if err != nil {
		return err
	}
	parent := filepath.Dir(exe)
	cleanupUpdateHelpers(parent)
	dir, err := os.MkdirTemp(parent, updateDirPrefix)
	if err != nil {
		return err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			_ = os.RemoveAll(dir)
		}
	}()
	if err = platform.Chmod(dir, 0700); err != nil {
		return err
	}
	latest, err := u.source.newer(ctx, version)
	if err != nil || latest != target {
		return fmt.Errorf("release changed or could not be confirmed")
	}
	next := filepath.Join(dir, updateName("next"))
	nextDigest, err := u.source.download(ctx, target, next)
	if err != nil {
		return err
	}
	if err = checkUpdateVersion(ctx, next, target); err != nil {
		return err
	}
	helper := filepath.Join(dir, updateName("helper"))
	current, err := platform.OpenFile(exe, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	_, err = writeUpdateBinary(helper, current, oldDigest)
	current.Close()
	if err != nil {
		return err
	}
	tokens, err := a.LoadTokens(homePath())
	if err != nil {
		return err
	}
	job := updateJob{Executable: exe, From: version, To: target, OldDigest: oldDigest, NewDigest: nextDigest, Instance: u.instance, Installation: tokens.InstallationID, PID: os.Getpid(), Port: u.port}
	if err = writePrivate(filepath.Join(dir, "job.json"), job); err != nil {
		return err
	}
	if err = writePrivate(updateStatusPath(), a.UpdateStatus{Current: version, Latest: target, Phase: "restarting"}); err != nil {
		return err
	}
	// Do not leave a window where it is possible to start another update after
	// the helper is given control.
	u.mu.Lock()
	u.state.Phase = "restarting"
	u.mu.Unlock()
	cmd := exec.Command(helper, "internal", "apply-update")
	cmd.Env = append(os.Environ(), "ADROUTE_HOME="+homePath())
	log, err := openUpdateLog()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = log, log
	platform.Detach(cmd)
	err = cmd.Start()
	log.Close()
	if err != nil {
		return err
	}
	handedOff = true
	go func() { _ = cmd.Wait() }()
	return nil
}

func checkUpdateVersion(ctx context.Context, path, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != want {
		return fmt.Errorf("release binary version does not match the confirmed tag")
	}
	return nil
}

func openUpdateLog() (*os.File, error) {
	path := paths().Log
	f, err := platform.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	st, e := f.Stat()
	m, me := platform.Stat(f)
	if e != nil || me != nil || !st.Mode().IsRegular() || m.Nlink != 1 || platform.ChmodFile(f, 0600) != nil {
		f.Close()
		return nil, fmt.Errorf("unsafe service log")
	}
	return f, nil
}

func applyWebUpdate() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(self)
	if filepath.Base(self) != updateName("helper") || !strings.HasPrefix(filepath.Base(dir), updateDirPrefix) {
		return fmt.Errorf("invalid update helper location")
	}
	var job updateJob
	if err = readUpdateJSON(filepath.Join(dir, "job.json"), &job); err != nil {
		return err
	}
	if job.From != version || !newerVersion(job.To, job.From) || !validUpdateHash(job.OldDigest) || !validUpdateHash(job.NewDigest) || !filepath.IsAbs(job.Executable) || filepath.Dir(job.Executable) != filepath.Dir(dir) || job.Port <= 0 || job.Port > 65535 || job.PID <= 0 || job.Instance == "" {
		return fmt.Errorf("invalid updater job")
	}
	phase, message := "error", "更新未完成；请重试或检查服务日志。"
	err = withControl(func() error {
		next := filepath.Join(dir, updateName("next"))
		backup := filepath.Join(dir, updateName("previous"))
		if current, e := hashUpdateBinary(job.Executable); e != nil || current != job.OldDigest {
			return fmt.Errorf("installed binary changed before update")
		}
		if staged, e := hashUpdateBinary(next); e != nil || staged != job.NewDigest {
			return fmt.Errorf("staged binary changed before update")
		}
		tokens, e := a.LoadTokens(homePath())
		if e != nil || tokens.InstallationID != job.Installation {
			return fmt.Errorf("update service installation changed")
		}
		if e = stopUpdateTarget(job, tokens); e != nil {
			return e
		}
		// Once old has moved aside we never overwrite a concurrent replacement.
		if e = platform.PublishNewFile(job.Executable, backup); e != nil {
			_, _ = launchAfterUpdate(job.Executable, job.From, job.Port)
			return e
		}
		if e = platform.PublishNewFile(next, job.Executable); e != nil {
			if restore := platform.PublishNewFile(backup, job.Executable); restore != nil {
				return fmt.Errorf("replacement and rollback failed; previous binary is retained: %w", restore)
			}
			if _, restore := launchAfterUpdate(job.Executable, job.From, job.Port); restore != nil {
				return restore
			}
			phase, message = "rolled_back", "无法替换程序，旧版已恢复。"
			return e
		}
		if _, e = launchAfterUpdate(job.Executable, job.To, job.Port); e != nil {
			failed := filepath.Join(dir, updateName("failed"))
			if restore := platform.PublishNewFile(job.Executable, failed); restore != nil {
				return fmt.Errorf("cannot move failed binary; previous binary is retained: %w", restore)
			}
			if restore := platform.PublishNewFile(backup, job.Executable); restore != nil {
				return fmt.Errorf("rollback failed; previous binary is retained: %w", restore)
			}
			if _, restore := launchAfterUpdate(job.Executable, job.From, job.Port); restore != nil {
				return restore
			}
			phase, message = "rolled_back", "新版未能启动，旧版已恢复。"
			return e
		}
		_ = os.Remove(backup)
		phase, message = "done", "更新完成。"
		return nil
	})
	if e := writePrivate(updateStatusPath(), a.UpdateStatus{Current: version, Latest: job.To, Phase: phase, Message: message}); e != nil {
		fmt.Fprintln(os.Stderr, "Web update result:", e)
	}
	if _, e := os.Lstat(filepath.Join(dir, updateName("previous"))); os.IsNotExist(e) {
		// Windows cannot delete this helper while it runs. Mark it for pruning by
		// the next update attempt; only a directory without a recovery binary is pruned.
		for _, name := range []string{"job.json", updateName("next"), updateName("failed")} {
			_ = os.Remove(filepath.Join(dir, name))
		}
		if e = os.Remove(self); e != nil {
			_ = os.WriteFile(filepath.Join(dir, "finished"), nil, 0600)
		}
		_ = os.Remove(dir)
	}
	return err
}

func cleanupUpdateHelpers(parent string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), updateDirPrefix) {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		if _, e := platform.Lstat(dir); e != nil {
			continue
		}
		if _, e := platform.Lstat(filepath.Join(dir, "finished")); e != nil {
			continue
		}
		if e := os.Remove(filepath.Join(dir, updateName("helper"))); e != nil && !os.IsNotExist(e) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, "finished"))
		_ = os.Remove(dir)
	}
}

func stopUpdateTarget(job updateJob, tokens a.Tokens) error {
	state := getStatus()
	if !state.Running || state.InstanceID != job.Instance || state.PID != job.PID || state.Port != job.Port || state.Version != job.From {
		return fmt.Errorf("running instance changed before update")
	}
	req, e := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/internal/shutdown", job.Port), nil)
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+tokens.AdminToken)
	req.Header.Set("X-Adroute-Instance", job.Instance)
	client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, e := client.Do(req)
	if e != nil {
		return e
	}
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("shutdown was not acknowledged")
	}
	if !waitUpdateExit(job.PID, 8*time.Second) {
		return fmt.Errorf("old process did not exit; installed binary was not touched")
	}
	return nil
}

func waitUpdateExit(pid int, timeout time.Duration) bool {
	until := time.Now().Add(timeout)
	for time.Now().Before(until) {
		if !platform.ProcessAlive(pid) {
			return true
		}
		time.Sleep(60 * time.Millisecond)
	}
	return !platform.ProcessAlive(pid)
}

func launchAfterUpdate(executable, want string, port int) (statusResult, error) {
	id, err := randomID()
	if err != nil {
		return statusResult{}, err
	}
	log, err := openUpdateLog()
	if err != nil {
		return statusResult{}, err
	}
	cmd := exec.Command(executable, "internal", "serve")
	cmd.Env = append(os.Environ(), "ADROUTE_HOME="+homePath(), "ADROUTE_PORT="+strconv.Itoa(port), "ADROUTE_INSTANCE_ID="+id)
	cmd.Stdout, cmd.Stderr = log, log
	platform.Detach(cmd)
	err = cmd.Start()
	log.Close()
	if err != nil {
		return statusResult{}, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		if state := getStatus(); state.Running && state.PID == cmd.Process.Pid && state.InstanceID == id && state.Version == want && state.Port == port {
			return state, nil
		}
		select {
		case <-done:
			return statusResult{}, fmt.Errorf("replacement process did not start")
		case <-time.After(80 * time.Millisecond):
		}
	}
	_ = cmd.Process.Kill()
	<-done
	if state, e := readState(); e == nil && state.InstanceID == id && state.PID == cmd.Process.Pid {
		_ = os.Remove(paths().State)
	}
	return statusResult{}, fmt.Errorf("replacement health check timed out")
}
