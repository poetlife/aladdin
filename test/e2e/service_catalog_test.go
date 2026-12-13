//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"

	"github.com/poetlife/aladdin/internal/rbac"
)

// 健康检查与反射必须覆盖**每一个**已注册的业务服务。
//
// 缺陷的形状是"少一个"：服务清单曾经是手写的第二份清单，RegistrationService
// 注册了 handler 却没有进清单，于是它的健康状态问不到、反射里也看不见——这两件
// 事都不会报错，排障时只表现为"这个服务好像不存在"。
//
// 为什么放端到端：清单的完整性取决于**装配**（注册动作与清单同处一处）。这里把
// 每一个服务名都问一遍，因此"再加一个服务却忘了进清单"这种回归也会被抓住——只要
// 那个新服务被加进下面这张表。
func TestServiceCatalogCoversEveryBusinessService(t *testing.T) {
	h := startServer(t, rbac.RoleViewer, testScope)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := grpc.NewClient(h.address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer func() { _ = conn.Close() }()

	health := healthv1.NewHealthClient(conn)

	// 进程整体：空服务名。
	resp, err := health.Check(ctx, &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("进程健康检查失败: %v", err)
	}
	if resp.GetStatus() != healthv1.HealthCheckResponse_SERVING {
		t.Errorf("进程状态 = %v，期望 SERVING", resp.GetStatus())
	}

	// 反射列出的服务集合。反射是双向流，因此单独开一条。
	stream, err := reflectionv1.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatalf("打开反射流失败: %v", err)
	}
	if err := stream.Send(&reflectionv1.ServerReflectionRequest{
		MessageRequest: &reflectionv1.ServerReflectionRequest_ListServices{ListServices: "*"},
	}); err != nil {
		t.Fatalf("发送反射请求失败: %v", err)
	}
	reflected, err := stream.Recv()
	if err != nil {
		t.Fatalf("读取反射响应失败: %v", err)
	}
	listed := map[string]bool{}
	for _, service := range reflected.GetListServicesResponse().GetService() {
		listed[service.GetName()] = true
	}

	for _, name := range []string{
		"aladdin.rbac.v1.RBACService",
		"aladdin.identity.v1.IdentityService",
		// 这一条就是缺陷本身：注册了 handler 而不在清单里时，健康检查回 NotFound、
		// 反射里也看不见它。
		"aladdin.identity.v1.RegistrationService",
		"aladdin.profile.v1.ProfileService",
		"aladdin.galaxy.v1.GalaxyService",
		"aladdin.events.v1.EventsService",
		"aladdin.telemetry.v1.TelemetryService",
		"aladdin.telemetry.v1.TelemetryAdminService",
		"aladdin.skill.v1.SkillService",
		"aladdin.skill.v1.SkillAdminService",
		"aladdin.ops.v1.OpsService",
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := health.Check(ctx, &healthv1.HealthCheckRequest{Service: name})
			if err != nil {
				t.Fatalf("%s 的健康状态查不到（服务清单漏了它？）: %v", name, err)
			}
			if resp.GetStatus() != healthv1.HealthCheckResponse_SERVING {
				t.Errorf("%s 状态 = %v，期望 SERVING", name, resp.GetStatus())
			}
			if !listed[name] {
				t.Errorf("反射里没有 %s（服务清单漏了它？）实际列出 %v", name, listed)
			}
		})
	}
}
