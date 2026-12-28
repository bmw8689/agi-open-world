package kernel

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// runSandbox 在受限子进程中执行 AGI 提交的代码。
// Phase 0：子进程 + 硬超时 + ulimit 内存限制 + 输出截断（硬约束，不可被治理修改）。
// 目标态（Phase 2+）：Firecracker microVM + 网络命名空间隔离。
// 沙箱并发闸门：这台机器只有 2 核，多个 node/py 同时起会把 load 打到 8+，
// 内核请求开始抖。限制同时只跑 runtime.GOMAXPROCS(0) 个（默认=核数）。
var sandboxSlots = make(chan struct{}, runtime.GOMAXPROCS(0))

func runSandbox(lang, source string) (string, bool) {
	sandboxSlots <- struct{}{}
	defer func() { <-sandboxSlots }()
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

	// 关键：sh -c 会再 fork 出 node。只杀 sh 时 node 仍持有输出管道，
	// cmd.Run 会永久阻塞（一个 while(true){} 就能卡死整个内核）。
	// WaitDelay 兜底关闭管道，随后对整个进程组发 SIGKILL。
	cmd.WaitDelay = 2 * time.Second
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	_ = cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	out := buf.Bytes()
	if len(out) > hardSandboxOutBytes {
		out = out[:hardSandboxOutBytes]
	}
	if ctx.Err() != nil {
		// 超时被杀 = 未完成，不算通过验收（曾经误判为 true，使无限循环的产物也能拿信用）。
		return string(out) + "\n[killed: timeout]", false
	}
	return string(out), cmd.ProcessState != nil && cmd.ProcessState.Success()
}
