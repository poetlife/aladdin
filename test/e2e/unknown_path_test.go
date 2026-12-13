//go:build e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/poetlife/aladdin/internal/rbac"
)

// 非 RPC 客户端问到未知地址时，回答必须是 404，不能是 500。
//
// 这类请求（浏览器直接导航、curl、扫描器）没有 RPC 协议可依，走的是中间件的
// HTTP 兜底；而那张映射表漏了"未实现"这一档，于是所有这类请求都被映射成 500。
// 一次地址打错因此呈现为"服务端坏了"，还会让外部监控把一次扫描算进错误率。
//
// 用非 RPC 的 content-type 发：带 Connect / gRPC 形状的请求由 connect-go 的错误
// 写出器按协议写出（未实现是 501），那条路径是协议自己的决定，不由中间件判第二遍。
func TestUnknownPathForNonRPCClientIs404(t *testing.T) {
	h := startServer(t, rbac.RoleViewer, testScope)

	client := &http.Client{Timeout: 5 * time.Second}
	for _, path := range []string{"/", "/nope", "/aladdin.nope.v1.Missing/Do"} {
		t.Run(path, func(t *testing.T) {
			resp, err := client.Post("http://"+h.address+path, "text/plain", strings.NewReader("x"))
			if err != nil {
				t.Fatalf("请求失败: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("状态码 = %d，期望 404（未知地址不是服务端故障）", resp.StatusCode)
			}
		})
	}
}
