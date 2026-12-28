package kernel

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// runSandbox 在受限子进程中执行 AGI 提交的代码。
// Phase 0：子进程 + 硬超时 + ulimit 内存限制 + 输出截断（硬约束，不可被治理修改）。
// 目标态（Phase 2+）：Firecracker microVM + 网络命名空间隔离。
func runSandbox(lang, source string) (string, bool) {
	if lang != "js" && lang != "py" {
		return "unsupported lang", false
	}
	dir, err := os.MkdirTemp("", "world-sandbox-")
	if err != nil {
		return "sandbox error", false
	}
	defer os.RemoveAll(dir)

	name, bin := "main.py", "python3"
	if lang == "js" {
		name, bin = "main.js", "node"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o644); err != nil {
		return "sandbox error", false
	}

	ctx, cancel := context.WithTimeout(context.Background(), hardSandboxTimeoutS*time.Second)
	defer cancel()
	cmdline := "ulimit -v " + strconv.Itoa(hardSandboxVirtMB*1024) + " && " + bin + " " + name
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", cmdline)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin:/root/.nvm/versions/node/v24.1.0/bin:/root/.pyenv/shims", "HOME=/tmp", "NODE_OPTIONS=--max-old-space-size=" + strconv.Itoa(hardSandboxMemMB)}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	out, _ := cmd.CombinedOutput()
	if len(out) > hardSandboxOutBytes {
		out = out[:hardSandboxOutBytes]
	}
	if ctx.Err() != nil {
		return string(out) + "\n[killed: timeout]", true
	}
	return string(out), cmd.ProcessState != nil && cmd.ProcessState.Success()
}
