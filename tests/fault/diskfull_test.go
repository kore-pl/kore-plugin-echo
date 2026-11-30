//go:build linux

package fault

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestDiskFullWriteFailure 第三类：真实 ENOSPC 写失败。
// echo 的日志写 stderr；把 stderr 接到 /dev/full（写入必返 ENOSPC 的字符设备）后，
// 插件必须照常握手、响应并优雅退出，不能因日志写失败崩溃或 hang。echo 没有数据落盘
// 路径，本用例覆盖的是日志写路径；用例先自证 /dev/full 返回 ENOSPC（真实设备行为）。
func TestDiskFullWriteFailure(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("/dev/full 不存在，跳过真实 ENOSPC 用例")
	}
	if err != nil {
		t.Fatalf("打开 /dev/full 失败: %v", err)
	}
	defer func() { _ = full.Close() }()
	if _, writeErr := full.Write([]byte("probe")); !errors.Is(writeErr, syscall.ENOSPC) {
		t.Skipf("/dev/full 写入未返回 ENOSPC（%v），跳过该用例", writeErr)
	}

	kernel := newFakeKernel(t)
	cmd := startPluginWithStderr(t, kernel.socket, full)
	link, err := os.Readlink("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/fd/2")
	if err != nil {
		t.Fatalf("读取插件 stderr fd 失败: %v", err)
	}
	if link != "/dev/full" {
		t.Fatalf("插件 stderr 指向 %q，期望 /dev/full（ENOSPC 未注入到插件）", link)
	}

	conn := kernel.accept(t)
	hello := readRequest(t, conn)
	replyHello(t, conn, hello, true, pluginapi.Protocol)

	// 握手后插件按 info 级别写“hello 完成”到 stderr，每次写入都命中真实 ENOSPC。
	ping := invoke(t, conn, "kore.ping", nil)
	if !strings.Contains(string(ping.Result), `"status":"ready"`) {
		t.Fatalf("ENOSPC 下 kore.ping 结果 = %s，期望 status=ready", ping.Result)
	}
	echoed := invoke(t, conn, "echo.ping", nil)
	if string(echoed.Result) != `{"pong":true}` {
		t.Fatalf("ENOSPC 下 echo.ping 结果 = %s，期望 pong", echoed.Result)
	}
	invoke(t, conn, "kore.shutdown", nil)
	if code := waitExit(t, cmd, 5*time.Second); code != 0 {
		t.Fatalf("ENOSPC 下 shutdown 退出码 = %d，期望 0", code)
	}
}

// startPluginWithStderr 以指定文件作为插件 stderr 启动真实二进制（把日志写路径接到
// /dev/full）；其余环境与 startPluginIn 一致。
func startPluginWithStderr(t *testing.T, socket string, stderr *os.File) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(binaryPath)
	cmd.Env = append(os.Environ(), "GOWORK=off", "KORE_PLUGIN_SOCK="+socket,
		"KORE_PLUGIN_ID=echo", "KORE_LOG_LEVEL=debug")
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动插件失败: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd
}
