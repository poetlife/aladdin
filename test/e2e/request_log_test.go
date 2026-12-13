//go:build e2e

package e2e

import (
	"testing"

	identityv1 "github.com/poetlife/aladdin/api/gen/aladdin/identity/v1"
	"github.com/poetlife/aladdin/internal/rbac"
)

// 请求留痕必须带 subject_id。
//
// 缺陷的形状是"恒缺失"：主体由内层认证中间件放进**子** context，而留痕在最外层
// 写——外层手里那份 context 是认证之前的，于是每条业务日志都少了这一维。它不会让
// 任何请求失败，只会让"这是谁做的"这个问题在日志里无从回答。
//
// 为什么放端到端：这条性质只取决于**装配**（遥测中间件包住认证中间件，而主体
// 由后者写入）。单测里把两段各自跑一遍都会通过。
func TestRequestLogCarriesSubjectID(t *testing.T) {
	h := startServer(t, rbac.RoleViewer, testScope)
	c := h.dial(t, testToken, testScope)

	ctx, cancel := c.Context()
	defer cancel()
	if _, err := identityv1.NewIdentityServiceClient(c.Conn()).
		WhoAmI(ctx, &identityv1.WhoAmIRequest{}); err != nil {
		t.Fatalf("WhoAmI 失败: %v", err)
	}

	for _, entry := range h.logs.FilterMessage("请求完成").All() {
		fields := entry.ContextMap()
		if fields["procedure"] != "/aladdin.identity.v1.IdentityService/WhoAmI" {
			continue
		}
		if fields["subject_id"] != testSubject {
			t.Errorf("subject_id = %v，期望 %q", fields["subject_id"], testSubject)
		}
		return
	}
	t.Fatal("没有找到 WhoAmI 的请求留痕")
}
