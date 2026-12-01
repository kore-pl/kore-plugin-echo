//go:build linux

package fault

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// cgroupHeadroom 是收紧 memory.max 时保留的余量：只够插件完成一次轻量响应，
// 不够同时持有 7 MiB 请求载荷与解码后的 params 拷贝（约 14 MiB）。
const cgroupHeadroom = 4 << 20

// cgroupPayloadBytes 是注入请求的参数长度：低于协议单帧上限 8 MiB（MaxFrameSize），
// 解码时载荷缓冲与 request 的 RawMessage 拷贝同时存活，足以越过收紧后的 memory.max。
const cgroupPayloadBytes = 7 << 20

// requireSystemdScope 检查宿主机是否具备真实 cgroup v2 + 非特权 systemd scope。
// 不满足时显式 Skip 并标注环境限制：本用例只做真实 cgroup 超限，不用进程内桩冒充。
func requireSystemdScope(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		t.Skipf("无 cgroup v2 统一层级（%v），跳过真实 cgroup 用例", err)
	}
	bin, lookErr := exec.LookPath("systemd-run")
	if lookErr != nil {
		t.Skipf("PATH 中没有 systemd-run，无法创建真实 systemd scope：%v", lookErr)
	}
	// 探测也走统一命名：不带 --unit 会生成不可预测的 run-p*.scope，留守 failed 记账
	// 无从枚举；命名后探测单元可被精确收尾（断言与判据均不变）。
	probeUnit := newFaultScopeUnit("probe")
	registerFaultScopeCleanup(t, probeUnit)
	probe := exec.Command(bin, "--user", "--scope", "--quiet",
		"--unit="+probeUnit, "-p", "MemoryMax=1G", "/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("systemd --user --scope 不可用（%v）：%s", err, strings.TrimSpace(string(out)))
	}
	return bin
}

// startPluginInScope 把真实 echo 二进制拉起在独立 transient scope 中；--scope 直接 exec
// 插件，因此 cmd.Process.Pid 就是插件进程 pid，可据此读取并收紧其 cgroup。
func startPluginInScope(t *testing.T, systemdRun, socket string) (*exec.Cmd, *safeBuffer) {
	t.Helper()
	// 统一命名 + 登记收尾：scope 可预测、可枚举，跑完不留 failed 记账。
	// 断言口径完全不变——仍只看插件是否被 cgroup OOM 以 SIGKILL 终止。
	unit := newFaultScopeUnit("cg")
	registerFaultScopeCleanup(t, unit)
	cmd := exec.Command(systemdRun, "--user", "--scope", "--quiet",
		"--unit="+unit, "-p", "MemoryMax=1G", binaryPath)
	cmd.Env = append(os.Environ(), "GOWORK=off",
		"KORE_PLUGIN_SOCK="+socket, "KORE_PLUGIN_ID=echo", "KORE_LOG_LEVEL=error")
	stderr := &safeBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 systemd scope 失败: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd, stderr
}

// pluginCgroupDir 返回插件进程所在 cgroup v2 目录的绝对路径。
func pluginCgroupDir(t *testing.T, pid int) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		t.Fatalf("读 /proc/%d/cgroup 失败: %v", pid, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return "/sys/fs/cgroup" + path
		}
	}
	t.Fatalf("pid %d 不在 cgroup v2 统一层级: %s", pid, data)
	return ""
}

// tightenCgroupMemory 关闭插件 cgroup 的 swap 并把 memory.max 收紧到当前用量 + headroom。
// 写入失败按“环境未把控制器委托给用户 scope”显式 Skip，不伪造超限结果。
func tightenCgroupMemory(t *testing.T, cgroupDir string, headroom int64) int64 {
	t.Helper()
	swapMax := filepath.Join(cgroupDir, "memory.swap.max")
	if _, err := os.Stat(swapMax); err == nil {
		if writeErr := os.WriteFile(swapMax, []byte("0"), 0); writeErr != nil {
			t.Skipf("写 memory.swap.max 失败（%v），无法保证 cgroup OOM", writeErr)
		}
	} else if swaps, readErr := os.ReadFile("/proc/swaps"); readErr == nil &&
		len(strings.Split(strings.TrimSpace(string(swaps)), "\n")) > 1 {
		t.Skip("宿主启用了 swap 但没有 memory.swap.max，无法保证 cgroup OOM")
	}

	raw, err := os.ReadFile(filepath.Join(cgroupDir, "memory.current"))
	if err != nil {
		t.Skipf("读 memory.current 失败（%v），当前环境无法收紧真实 cgroup 内存", err)
	}
	current, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if parseErr != nil {
		t.Fatalf("解析 memory.current=%q 失败: %v", raw, parseErr)
	}
	limit := current + headroom
	if writeErr := os.WriteFile(filepath.Join(cgroupDir, "memory.max"),
		[]byte(strconv.FormatInt(limit, 10)), 0); writeErr != nil {
		t.Skipf("写 memory.max 失败（%v），memory 控制器未委托给用户 scope", writeErr)
	}
	got, err := os.ReadFile(filepath.Join(cgroupDir, "memory.max"))
	if err != nil {
		t.Fatalf("回读 memory.max 失败: %v", err)
	}
	if strings.TrimSpace(string(got)) != strconv.FormatInt(limit, 10) {
		t.Fatalf("memory.max 未生效: got=%q want=%d", got, limit)
	}
	return limit
}

// TestCgroupMemoryLimit 第四类：真实 cgroup v2 内存超限。
// 用 systemd 临时 scope 起真实插件，收紧该 scope 的 memory.max 后发送接近协议上限的
// 请求，断言插件被 cgroup OOM killer 以 SIGKILL 终止、连接断开且无响应帧。
func TestCgroupMemoryLimit(t *testing.T) {
	systemdRun := requireSystemdScope(t)
	kernel := newFakeKernel(t)
	cmd, stderr := startPluginInScope(t, systemdRun, kernel.socket)
	conn := kernel.accept(t)
	hello := readRequest(t, conn)
	replyHello(t, conn, hello, true, pluginapi.Protocol)

	// 收紧前证明插件在 scope 内健康服务，排除“启动即失败”的假通过。
	ping := invoke(t, conn, "kore.ping", nil)
	if !strings.Contains(string(ping.Result), `"status":"ready"`) {
		t.Fatalf("收紧 cgroup 前 kore.ping 结果 = %s，期望 status=ready", ping.Result)
	}

	cgroupDir := pluginCgroupDir(t, cmd.Process.Pid)
	limit := tightenCgroupMemory(t, cgroupDir, cgroupHeadroom)
	t.Logf("真实 cgroup v2 限制已生效: %s/memory.max=%d（当前用量 + %d 字节）",
		cgroupDir, limit, cgroupHeadroom)
	// 收紧后再做一次轻量调用，证明限制高于当前用量、插件仍健康；随后的大请求才是超限触发点。
	if alive := invoke(t, conn, "kore.ping", nil); !strings.Contains(string(alive.Result), `"status":"ready"`) {
		t.Fatalf("收紧 cgroup 后轻量请求结果 = %s，期望 status=ready", alive.Result)
	}

	pad := strings.Repeat("x", cgroupPayloadBytes)
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "req-cg-oom", ReqID: "r-cg-oom",
		Method: "echo.echo",
		Params: []byte(`{"pad":"` + pad + `"}`),
	}
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		t.Logf("写超限请求时连接已断开（OOM 可能在写入期间发生）: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if frame, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize); err == nil {
		t.Fatalf("cgroup 内存超限后仍收到 %d 字节响应帧，限制未生效", len(frame))
	}

	waitErr := waitPluginExit(t, cmd, 5*time.Second)
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok {
		t.Fatalf("插件退出错误类型=%T（%v），期望被 SIGKILL", waitErr, waitErr)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("插件退出状态=%v，期望 SIGKILL（cgroup OOM killer）；stderr=%s",
			exitErr, stderr.String())
	}
}

// waitPluginExit 等待插件退出；超时即失败，避免把 hang 误判成 OOM。
func waitPluginExit(t *testing.T, cmd *exec.Cmd, timeout time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("插件 %s 内未退出（疑似 hang，不是 OOM kill）", timeout)
		return nil
	}
}
