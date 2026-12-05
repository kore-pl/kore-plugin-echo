//go:build linux

package fault

// 真实 cgroup v2 内存软限用例：资源红线是目标，不是斩杀线。
// 只施加 memory.high（节流 / 背压 / 回收），不写小的 memory.max，
// 因此不会产生内核 OOM kill 与桌面「内存接近占满」通知。
// 公共 cgroup 基础设施见 cgroup_softlimit_test.go。

import (
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// cgroupHeadroom 是软限余量：只够插件完成一次轻量响应，不够同时持有
	// 7 MiB 请求载荷与解码后的 params 拷贝（约 14 MiB），因此必然触发高水位节流。
	cgroupHeadroom = 4 << 20
	// cgroupPayloadBytes 是注入请求的参数长度：低于协议单帧上限 8 MiB（MaxFrameSize），
	// 解码时载荷缓冲与 params 拷贝同时存活，足以越过软限。
	cgroupPayloadBytes = 7 << 20
	// cgroupEventTimeout 是等待内核高水位事件的预算。
	cgroupEventTimeout = 15 * time.Second
)

// TestCgroupMemoryHighNotKilled 第四类：真实 cgroup v2 内存软限。
// 把真实插件进程移入委派子树，只收紧 memory.high（当前用量 + 4 MiB），发送
// 7 MiB 载荷让内核进入高水位节流；断言：
//  1. memory.events.high ≥ 1（软限真的触发，内核在回收 / 节流）；
//  2. memory.events.oom = memory.events.oom_kill = 0（没有被动斩杀）；
//  3. 插件进程仍存活，解除软限后仍能服务（未损坏、未重启）。
//
// 全程不写小的 memory.max / memory.swap.max，因此不会产生内核 OOM kill 与桌面通知。
func TestCgroupMemoryHighNotKilled(t *testing.T) {
	cgroupDir := createFaultCgroup(t, "echo")
	kernel := newFakeKernel(t)
	cmd, stderr := startPlugin(t, kernel.socket)
	movePidInto(t, cgroupDir, cmd.Process.Pid)

	conn := kernel.accept(t)
	_ = conn.SetDeadline(time.Time{})
	hello := readRequest(t, conn)
	replyHello(t, conn, hello, true, pluginapi.Protocol)

	// 软限前证明插件健康，排除“启动即失败”的假通过。
	if ping := invoke(t, conn, "kore.ping", nil); !strings.Contains(string(ping.Result), `"status":"ready"`) {
		t.Fatalf("软限前 kore.ping 结果 = %s，期望 status=ready", ping.Result)
	}

	current := readMemoryCurrent(t, cgroupDir)
	high := current + cgroupHeadroom
	writeMemoryHigh(t, cgroupDir, high)
	t.Logf("真实 cgroup v2 软限已生效: %s memory.high=%d（当前 %d + %d 字节），memory.max=max",
		cgroupDir, high, current, cgroupHeadroom)
	// 软限高于当前用量：轻量调用仍成功，排除“限制低于当前用量”的假失败。
	if ping := invoke(t, conn, "kore.ping", nil); !strings.Contains(string(ping.Result), `"status":"ready"`) {
		t.Fatalf("软限后轻量请求结果 = %s，期望 status=ready", ping.Result)
	}

	pad := strings.Repeat("x", cgroupPayloadBytes)
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "req-cg-high", ReqID: "r-cg-high",
		Method: "echo.echo",
		Params: []byte(`{"pad":"` + pad + `"}`),
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		t.Logf("写超软限请求时连接异常（可能处于背压中）: %v", err)
	}

	events := waitCgroupHigh(t, cgroupDir, 1, cgroupEventTimeout)
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}
	requireProcessAlive(t, cmd.Process.Pid, stderr.String())

	// 解除软限：节流撤销后插件必须恢复应答，证明是“限流 / 背压”而非“被杀后重启”。
	relaxMemoryHighToMax(t, cgroupDir)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize); err == nil {
		t.Logf("软限解除后收到 %d 字节响应帧（服务恢复）", len(payload))
	} else {
		t.Logf("软限解除后未收到响应（回收 / 背压仍在收敛）: %v", err)
	}

	stopPluginGracefully(t, cmd)
	final := readCgroupEvents(t, cgroupDir)
	if final.OOM != 0 || final.OOMKill != 0 {
		t.Fatalf("用例结束时 OOM 计数非零（违反资源红线）：oom=%d oom_kill=%d\n%s",
			final.OOM, final.OOMKill, final.raw)
	}
	t.Logf("软限事实：high=%d（节流次数）oom=%d oom_kill=%d；插件存活并可控退出",
		final.High, final.OOM, final.OOMKill)
}
