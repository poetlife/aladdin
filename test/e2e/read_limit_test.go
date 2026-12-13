//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	telemetryv1 "github.com/poetlife/aladdin/api/gen/aladdin/telemetry/v1"
	"github.com/poetlife/aladdin/internal/rbac"
)

// **每个** Connect 服务都必须有请求体读上限，不只是 galaxy。
//
// 缺陷的形状是"只有一处有"：上限曾经只配在 GalaxyService 上，其余十个服务沿用
// 框架默认——不限制。而进程的 MemoryMax 是 256M，一次几 MB 的请求就够把服务端
// 连同其它在途请求一起打死。
//
// 用**公开方法**测，是因为它让"修复前"与"修复后"的差别最干净：`ReportEvents`
// 对内容本身是宽容的（未登记的动作静默丢弃、超出限流的批次也只丢这一批），因此
// 没有读上限时它返回成功——而那正是危险之处：8 MiB 的正文已经被整份读进内存了。
// 上限生效之后，同一个请求在协议层就被拒成 ResourceExhausted。
//
// 断言的是"明显超出任何合理上限的请求被拒"，不写死具体取值：上限是常量，
// 调整它不该让用例失败。
func TestOversizedRequestIsRejectedAtProtocolLevel(t *testing.T) {
	h := startServer(t, rbac.RoleViewer, testScope)
	conn := anonymousConn(t, h)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 约 8 MiB 的合法事件批次：无论上限被取成 512 KiB 还是 1 MiB，它都远超。
	// 事件本身是合法的（登记过的动作与允许的键），因此修复前它会被接受。
	const perEvent = 2048
	events := make([]*telemetryv1.Event, 0, 4096)
	for range 4096 {
		events = append(events, &telemetryv1.Event{
			Client:  telemetryv1.Client_CLIENT_WEB,
			Surface: telemetryv1.Surface_SURFACE_WEB_AUTH,
			Action:  telemetryv1.Action_ACTION_AUTH_LOGIN,
			Result:  telemetryv1.Result_RESULT_FAIL,
			Attrs:   map[string]string{"channel": strings.Repeat("x", perEvent)},
		})
	}

	_, err := telemetryv1.NewTelemetryServiceClient(conn).
		ReportEvents(ctx, &telemetryv1.ReportEventsRequest{Events: events})
	if got := rpcCode(err); got != codeResourceExhausted {
		t.Fatalf("超限请求的错误码 = %d，期望 ResourceExhausted（没有读上限时它会被整份读进内存）(err=%v)",
			got, err)
	}
}
