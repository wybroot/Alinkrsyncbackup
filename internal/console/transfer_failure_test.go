package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"alinkbackup/internal/backup"
)

func TestTransferFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		cmd, diagnostic, want string
		retry                 bool
	}{
		{"exit 23", "", "部分文件或属性", false},
		{"exit 24", "", "源文件消失", false},
		{"exit 30", "timeout in data send/receive", "传输超时", true},
		{"exit 30", "Permission denied", "访问被拒绝", false},
		{"exit 30", "Permission denied (13) timeout in data send/receive", "访问被拒绝", false},
		{"exit 30", "Permission denied (publickey) timeout in data send/receive", "身份验证失败", false},
		{"exit 30", "Load key private: invalid format", "身份验证失败", false},
		{"exit 35", "REMOTE HOST IDENTIFICATION HAS CHANGED", "主机公钥核对失败", false},
		{"exit 35", "Host key verification failed", "主机公钥核对失败", false},
		{"exit 24", "file has vanished", "源文件消失", false},
		{"exit 35", "", "连接超时", true},
		{"exit 255", "Connection timed out", "连接超时", false},
		{"exit 255", "Connection timed out during banner exchange", "连接超时", false},
		{"exit 255", "Connection refused", "网络连接失败", false},
		{"exit 255", "Permission denied (publickey)", "身份验证失败", false},
		{"exit 255", "Host key verification failed", "主机公钥核对失败", false},
		{"exit 12", "unable to chdir to restricted dir", "源目录不可用", false},
		{"kill -TERM $$", "", "进程异常终止", false},
	} {
		err := exec.Command("/bin/sh", "-c", tc.cmd).Run()
		if err == nil {
			t.Fatal("expected failed command")
		}
		err = fmt.Errorf("rsync %w %s private-path", err, tc.diagnostic)
		if got := reason(err); !strings.Contains(got, tc.want) || strings.Contains(got, "private") || strings.Contains(got, "退出码 -1") || transientTransfer(err) != tc.retry {
			t.Errorf("%s %s: %s, retry %v", tc.cmd, tc.diagnostic, got, transientTransfer(err))
		}
	}
}

// Remove a later file only after the receiver starts writing the first
// large one. This exercises the real rsync sender's vanished-file path.
func TestVanishedDuringTransfer(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	run := func() string {
		a.key = token()
		return a.post(t, "jobs/"+job+"/runs", "{}")
	}
	old := run()
	_, err := f.c.runOne(t.Context())
	must(t, err)
	body, err := json.Marshal(settingsRequest{Base: 1, Values: &runtimeSettings{Concurrency: 1, RsyncKiB: 256, BackupHours: 1, CopyHours: 12}, Current: "test-password"})
	must(t, err)
	a.call(t, "POST", "settings/apply", string(body), 200)
	must(t, os.WriteFile(filepath.Join(f.src, "a-large"), make([]byte, 512<<10), 0600))
	last := filepath.Join(f.src, "z-vanishing")
	must(t, os.WriteFile(last, []byte("gone"), 0600))
	id := run()
	done := make(chan error, 1)
	go func() { _, err := f.c.runOne(t.Context()); done <- err }()
	tree := filepath.Join(f.c.store.Pool, "work", id, "tree")
	for {
		files, _ := os.ReadDir(tree)
		if len(files) > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatal("receiver did not start", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	removeErr := os.Remove(last)
	must(t, <-done)
	must(t, removeErr)
	var detail struct{ Run record }
	raw := a.call(t, "GET", "runs/"+id, "", 200)
	must(t, json.Unmarshal([]byte(raw), &detail))
	r := detail.Run
	if r["state"] != "failed" || r["estimateExit"] != "0" || r["transferExit"] != "24" || !strings.Contains(r["phase"], "源文件消失") || strings.Contains(raw, "z-vanishing") {
		t.Error(r)
	}
	if _, err := os.Stat(filepath.Join(f.c.store.Pool, "snapshots", id)); !os.IsNotExist(err) {
		t.Fatal("failed transfer published", err)
	}
	out := filepath.Join(t.TempDir(), "restored")
	_, err = f.c.store.Restore(t.Context(), old, "", out, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(out, "报告"))
	must(t, err)
	if string(data) != "secret file" {
		t.Fatal("old backup damaged")
	}
}

func TestTimeoutPhase(t *testing.T) {
	exit := exec.Command("/bin/sh", "-c", "exit 30").Run()
	err := fmt.Errorf("rsync %w timeout in data send/receive", exit)
	if got := runFailure(err, "estimate"); !strings.HasPrefix(got, "容量估算超时") {
		t.Fatal(got)
	}
	if got := runFailure(err, "transfer"); !strings.HasPrefix(got, "传输超时") {
		t.Fatal(got)
	}
	if got := runFailure(fmt.Errorf("rsync %w Host key verification failed", exit), "estimate"); !strings.Contains(got, "主机公钥") {
		t.Fatal(got)
	}
}

func TestTimeoutWithCapacityBlock(t *testing.T) {
	exit := exec.Command("/bin/sh", "-c", "exit 30").Run()
	for _, stage := range []string{"estimate", "transfer"} {
		err := errors.Join(backup.ErrCapacity, fmt.Errorf("rsync %w timeout in data send/receive", exit))
		if got := runFailure(err, stage); got != backup.ErrCapacity.Error() || transientTransfer(err) {
			t.Errorf("%s: %s, retry %v", stage, got, transientTransfer(err))
		}
	}
}

func TestQuotaFailureIsNotNetworkTimeout(t *testing.T) {
	exit := exec.Command("/bin/sh", "-c", "exit 30").Run()
	for _, cause := range []error{backup.ErrQuota, &os.PathError{Op: "write", Path: "private", Err: syscall.EDQUOT}} {
		err := errors.Join(exit, cause)
		if transientTransfer(err) || runFailure(err, "estimate") != backup.ErrQuota.Error() || runFailure(err, "transfer") != backup.ErrQuota.Error() {
			t.Fatal(err)
		}
	}
}
