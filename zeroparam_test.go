package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestReloadZeroParamWriteIsNotInvalid 是 G-33 判据 A1（写操作零参数不得返回
// E_INVALID）的 in-process 回归证明。
//
// 目标方法选择（诚实说明）：echo 只用于验证 install → hello → invoke → 崩溃重启
// 链路，不提供任何业务写方法。业务动词里 ping / echo / slow / timeout 都是只读或
// 探针，crash 会 os.Exit(7)（进程内测试会被直接杀掉）。因此选唯一一个「真正改变
// 插件状态、契约上不需要任何入参、且不碰真系统」的协议写/动作方法 kore.reload
// （触发配置重载）：dispatch() 对它完全忽略 params，零参数不是畸形输入，而是
// 「用户点一下就执行」的真实形态，结果必须是正常执行结果而不是 E_INVALID。
//
// 全程 in-process：直接调与 serve() 同一个 dispatch() 入口；用本包既有的
// testConfig() / testLogger() 假配置与假日志替身，不读环境变量、不建 UDS、不跑真
// 二进制、不碰文件/网络/root/运行态（G-29）。执行面命中由两处证明：① kore.reload
// 分支独有的结果字面量 {"ok":true,"config_digest":""} 被原样回显（参数校验挡回只会
// 得到 E_INVALID + nil Result）；② kore.shutdown 分支在记录型 fake logger 里留下
// 日志，证明写分支真的跑到了，不是被参数校验挡回后的假成功。
func TestReloadZeroParamWriteIsNotInvalid(t *testing.T) {
	cfg := testConfig()

	t.Run("kore.reload 零参数触发配置重载", func(t *testing.T) {
		req := &pluginapi.Request{
			Type: pluginapi.TypeRequest, ID: "zp-reload", ReqID: "zp-reload",
			Method: "kore.reload",
			// Params 刻意完全不提供：零参数写操作。
		}
		response, shutdown := dispatch(req, cfg, testLogger())
		assertZeroParamNotInvalid(t, response, req.ReqID)
		if shutdown {
			t.Fatal("kore.reload 不应触发 kore.shutdown")
		}
		if got, want := string(response.Result), `{"ok":true,"config_digest":""}`; got != want {
			t.Fatalf("零参数 reload 结果=%s，期望 %s（执行面未命中 reload 分支）", got, want)
		}
	})

	t.Run("kore.shutdown 零参数控制动作", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		req := &pluginapi.Request{
			Type: pluginapi.TypeRequest, ID: "zp-shutdown", ReqID: "zp-shutdown",
			Method: "kore.shutdown",
		}
		response, shutdown := dispatch(req, cfg, logger)
		assertZeroParamNotInvalid(t, response, req.ReqID)
		if !shutdown {
			t.Fatal("kore.shutdown 应返回 shutdown=true")
		}
		// fake 记录到日志即证明执行面真的走到写分支，而不是被参数校验挡回后的假成功。
		if !strings.Contains(logs.String(), "收到 kore.shutdown") {
			t.Fatalf("fake logger 未记录 kore.shutdown 执行，疑似未走到写分支: %q", logs.String())
		}
		if got, want := string(response.Result), `{"ok":true}`; got != want {
			t.Fatalf("零参数 shutdown 结果=%s，期望 %s", got, want)
		}
	})
}

// assertZeroParamNotInvalid 断言零参数写操作不返回 E_INVALID（G-33 A1）：
// 只允许 success（Error==nil）或 E_NEED_ROOT / E_UNAVAILABLE / E_CONFIRM_REQUIRED。
func assertZeroParamNotInvalid(t *testing.T, response *pluginapi.Response, wantReqID string) {
	t.Helper()
	if response == nil {
		t.Fatal("dispatch 返回 nil 响应")
	}
	if response.ReqID != wantReqID {
		t.Fatalf("req_id=%q，期望回显 %q", response.ReqID, wantReqID)
	}
	if response.Error == nil {
		return // success：A1 最理想结果
	}
	if response.Error.Code == pluginapi.E_INVALID {
		t.Fatalf("零参数写返回 E_INVALID（违反 G-33 A1）: %s", response.Error.Message)
	}
	switch response.Error.Code {
	case pluginapi.E_NEED_ROOT, "E_UNAVAILABLE", "E_CONFIRM_REQUIRED":
		t.Logf("允许的环境性错误 code=%s message=%s", response.Error.Code, response.Error.Message)
	default:
		t.Fatalf("零参数写返回不允许的错误: code=%s message=%s", response.Error.Code, response.Error.Message)
	}
}
