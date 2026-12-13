package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"
	"connectrpc.com/grpcreflect"
	"go.uber.org/zap"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/poetlife/aladdin/internal/galaxy"
	"github.com/poetlife/aladdin/internal/observability"
	"github.com/poetlife/aladdin/internal/rbac"
	"github.com/poetlife/aladdin/internal/server/interceptor"
)

// infraProcedurePrefixes 是不参与业务鉴权的基础设施服务。
//
// 它们由 Connect 官方组件提供（健康检查、反射），没有 aladdin 的权限注解，
// 因此必须显式放行。这与"未声明注解即默认拒绝"并不矛盾：那条规则针对的是
// **业务方法**，而这两个是框架服务，由编排系统与调试工具调用。
//
// 这份清单应当保持极短。任何业务方法进入它都是缺陷。
//
// 用**精确过程名**而不是服务前缀：这两个框架服务各只有一个方法，前缀匹配会让
// `/grpc.health.v1.Health/<任意串>` 也吃到放行与指标归一的豁免——那与
// "指标属性必须有界"背道而驰（见 procedureOf）。
var infraProcedures = []string{
	"/" + grpchealth.HealthV1ServiceName + "/Check",
	"/" + grpchealth.HealthV1ServiceName + "/Watch",
	// 反射服务的方法名是 gRPC 协议的一部分（不随实现演进而改），因此这里写成
	// 字面量。grpcreflect 只导出服务名，方法名在它自己的包内不可见。
	"/" + grpcreflect.ReflectV1ServiceName + "/ServerReflectionInfo",
	"/" + grpcreflect.ReflectV1AlphaServiceName + "/ServerReflectionInfo",
}

func isInfraProcedure(path string) bool {
	for _, procedure := range infraProcedures {
		if path == procedure {
			return true
		}
	}
	return false
}

// browserEntryPaths 是浏览器直接导航进入的**非 RPC** 入口。
//
// 它们与 infraProcedures 的区别是**类别**而不是松紧：
//
//   - 那份清单里是 Connect 官方组件提供的框架服务，它们**确实是 RPC**，
//     只是没有 aladdin 的权限注解；
//   - 这份清单里根本不是 RPC。浏览器导航带不了 Authorization 头，而 rbac 的
//     方法注解体系回答的是"这是哪个 RPC 方法"——这些路径在 proto 里没有、
//     也不该有方法描述符，因此必须在 rbac.Resolve 之前放行。
//
// 两份清单的边界要守住：**任何 RPC 过程名（形如 /pkg.Service/Method）进入
// 这份清单都是缺陷**，反之亦然。这份清单同样应当保持极短。
//
// 用精确路径而不是前缀：前缀会让将来某个业务路径误吃前缀而被静默放行，
// 也会让遥测的路径归一失去上界。
//
// **唯一一处例外是 galaxy 的发布地址**，它在下面单独处理：它的最后一段是
// 不可猜的工程标识，因此不可能枚举成一张精确路径表。那条入口的注册、放行与
// 指标归一都引用同一个前缀常量，三处不会漂移。
// browserEntryPaths 由**渠道清单派生**（见 redirect_login_flow.go 的
// redirectChannels）：加一个重定向型渠道时，端点注册与这里的放行一起变，
// 不会出现"注册了却忘了放行"——那会表现为一次 401，而不是"找不到页面"。
var browserEntryPaths = browserEntryPathsOf(redirectChannels())

// browserEntryPathsOf 把渠道清单摊成一张路径表。
func browserEntryPathsOf(channels []redirectChannel) map[string]bool {
	paths := make(map[string]bool, len(channels)*2)
	for _, channel := range channels {
		paths[channel.startPath] = true
		paths[channel.callbackPath] = true
	}
	return paths
}

// isBrowserEntry 判定一条路径是不是浏览器直连的非 RPC 入口（唯一入口）。
func isBrowserEntry(path string) bool {
	if browserEntryPaths[path] {
		return true
	}
	// 发布地址：`<发布域>/g/<工程标识>`。前缀之外的形状由 handler 自己判
	// （多一段路径就不是一个工程标识），这里只负责"它不走鉴权"。
	return strings.HasPrefix(path, galaxy.PublicPathPrefix)
}

// procedureUnmatched 是未落在任何已注册服务下的路径共用的指标属性值。
//
// 直接拿 r.URL.Path 当指标属性会让任意路径（扫描器、拼错的地址）各占一个
// 时序，时序数量随流量增长——这正是"指标属性必须有界"要防的事。
const procedureUnmatched = "unmatched"

// registeredProcedures 把"注册到 mux 的路径"折成一张**方法级**的取值表。
//
// mux 上一条 RPC 服务是按 `/pkg.Service/` 这个前缀注册的，但指标属性必须是
// **精确的过程名**：前缀匹配会让 `/pkg.Service/<任意随机串>` 也通过归一，
// 于是任意一次扫描都能为同一个服务造出无穷多个时序——那正是上面那条约束要防
// 的事。因此服务路径在这里展开成它真实注册的方法列表（描述符是唯一信源），
// 未命中这张表的一律归一到 procedureUnmatched。
//
// 非服务的前缀挂载（只有 galaxy 的发布地址）不展开：它的最后一段是不可猜的
// 工程标识，由 procedureOf 按前缀单独归一。
func registeredProcedures(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths)+len(infraProcedures))
	for _, path := range paths {
		service, ok := serviceNameOf(path)
		if !ok {
			if !strings.HasSuffix(path, "/") {
				set[path] = true
			}
			continue
		}
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
		if err != nil {
			continue
		}
		serviceDesc, ok := desc.(protoreflect.ServiceDescriptor)
		if !ok {
			continue
		}
		methods := serviceDesc.Methods()
		for i := range methods.Len() {
			set["/"+service+"/"+string(methods.Get(i).Name())] = true
		}
	}
	// 框架服务（健康检查、反射）不在上面那张注册表里：反射服务的描述符是它自己
	// 嵌入式的那一份，名字与对外过程名不同。它们是显式清单，见 infraProcedures。
	for _, procedure := range infraProcedures {
		set[procedure] = true
	}
	return set
}

// serviceNameOf 判定一条注册路径是不是 RPC 服务前缀，是则返回服务全名。
//
// 形状是 `/pkg.Service/`：一段、带点、以斜杠结尾。发布地址 `/g/` 也以斜杠
// 结尾，但它的那一段不带点——它不是一个服务。
func serviceNameOf(path string) (string, bool) {
	if !strings.HasPrefix(path, "/") || !strings.HasSuffix(path, "/") {
		return "", false
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/")
	if inner == "" || strings.Contains(inner, "/") || !strings.Contains(inner, ".") {
		return "", false
	}
	return inner, true
}

// telemetryMiddleware 在 HTTP 层起 server span、回写链路标识并记录请求指标。
//
// 它必须排在最外层：被拒绝的请求同样需要留痕，否则无法回答
// "是谁在反复尝试越权"。
//
// 三种 RPC 协议（Connect / gRPC / gRPC-Web）的元数据都落在 HTTP 头里，
// 因此**只有这一处提取点**，一次实现同时覆盖三种协议。
type telemetryMiddleware struct {
	metrics *observability.Metrics
	logger  *zap.Logger
	// procedures 是注册到 mux 的**方法级**过程名集合，用于把请求路径归一成
	// 有界取值（见 registeredProcedures）。
	procedures map[string]bool
}

func (m *telemetryMiddleware) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		procedure := m.procedureOf(r.URL.Path)
		// 请求级的**可变**主体载体：主体由内层中间件放进它自己那份子 context，
		// 外层手里这份 ctx 看不到（context 不可变）。留痕在外层写，因此它拿到的
		// 必须是这个指针，而不是进入认证之前的那个 context。
		ctx, _ := observability.StartServerSpan(r.Context(), r.Header, procedure)
		ctx = interceptor.WithSubjectSink(ctx)

		// 响应头必须在写出任何响应字节之前设置，否则会被丢弃。
		// 跨域部署时还需要配合 Access-Control-Expose-Headers 把它们暴露给浏览器
		// （见 docs/observability.md）。
		observability.WriteTraceHeaders(ctx, w.Header())

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		started := time.Now()
		// 上报端标识在这里**校验后取一次**：一个不在白名单里的原值不能变成日志里
		// 的一个新取值（见 observability.ClientFromHeader）。
		client, _ := observability.ClientFromHeader(r.Header)
		defer func() {
			elapsed := time.Since(started)
			observability.EndServerSpan(ctx, rec.status)
			m.metrics.ServerRequest(ctx, procedure, strconv.Itoa(rec.status), elapsed)
			m.logRequest(ctx, procedure, client, rec.status, elapsed)
		}()

		next.ServeHTTP(rec, r.WithContext(ctx))
	})
}

// logRequest 为每个完成的请求留一行。
//
// 这是"拿着 trace_id 就能搜到东西"的前提。在这之前，服务端唯一会写 trace_id
// 的地方是 RBAC 判定留痕，于是 Login / Refresh / WhoAmI / GetSessionPermissions
// 这些不走判定的请求虽然起了 span、也回写了响应头，却一行日志都没有——
// 拿着它们返回的 trace_id 去搜日志会一无所获，而浏览器打开页面时最先发的
// 恰恰就是这几个方法。
//
// 只记过程名、结果码、耗时、上报端与主体标识，**不记请求体**：Login 的请求体里
// 装的就是凭证，而凭证绝不允许进日志（见 docs/design/config/credentials.md）。
//
// client 为空表示请求未携带（或携带了一个不在白名单里的）上报端标识，
// 此时**不写这个字段**——写一个未校验的原值会让"按端检索"失去上界。
//
// subject_id 取自**请求级载体**而不是 ctx：主体是在内层中间件里放进它自己那份
// 子 context 的，外层这份 ctx 看不到（见 interceptor.SubjectSink）。
func (m *telemetryMiddleware) logRequest(ctx context.Context, procedure, client string, status int, elapsed time.Duration) {
	logger := observability.SpanLogger(ctx, m.logger)
	if logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("procedure", procedure),
		zap.Int("status", status),
		// 毫秒而不是 zap.Duration 的秒：秒的浮点数（0.000617208）要数零才读得出，
		// 而毫秒既可读、又能直接用查询语句比较。键名带单位，避免读者去猜。
		zap.Float64("duration_ms", elapsed.Seconds()*1000),
	}
	if client != "" {
		fields = append(fields, zap.String("client", client))
	}
	if subject, ok := subjectForLog(ctx); ok {
		fields = append(fields, zap.String("subject_id", subject.ID))
	}

	// 高频探针与未匹配到任何服务的路径（扫描器、拼错的地址）降到 DEBUG：
	// 它们同样需要可追溯，但不该把日志淹成心跳与噪声。
	if isInfraProcedure(procedure) || procedure == procedureUnmatched {
		logger.Debug("请求完成", fields...)
		return
	}
	logger.Info("请求完成", fields...)
}

// subjectForLog 取回这次请求的主体，供请求留痕书写 subject_id。
//
// 先看请求级载体（它是唯一能在**外层**看到内层认证结果的地方），再退回 ctx
// （直接调用的测试与不经认证的路径）。
func subjectForLog(ctx context.Context) (rbac.Subject, bool) {
	if sink, ok := interceptor.SubjectSinkFromContext(ctx); ok {
		if subject, filled := sink.Subject(); filled {
			return subject, true
		}
	}
	return interceptor.SubjectFromContext(ctx)
}

// procedureOf 把请求路径归一成有界的指标属性值。
//
// 取值只有三类：发布地址归一到它的前缀、**精确命中**一个已注册过程名时取该
// 过程名、其余一律 procedureUnmatched。刻意不做前缀匹配：`/pkg.Service/<随机串>`
// 若原样成为属性值，扫一次就能造出无穷多个时序（见 registeredProcedures）。
func (m *telemetryMiddleware) procedureOf(path string) string {
	// 发布地址的最后一段是**不可猜的工程标识**。直接拿它当指标属性会让时序
	// 数量随被访问的页面数增长，而"每个页面各占一个时序"正是这条约束要防的事。
	// 归一到前缀：前缀之外的部分没有可聚合的信息。
	if strings.HasPrefix(path, galaxy.PublicPathPrefix) {
		return galaxy.PublicPathPrefix
	}
	if m.procedures[path] {
		return path
	}
	return procedureUnmatched
}

// statusRecorder 记录响应状态码，供 span 与请求指标使用。
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

// Write 记录"已经写过响应"，避免后续的 WriteHeader 把状态码改掉。
//
// 不写响应头直接写体时，net/http 隐含 200，这里必须与之保持一致。
func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// Flush 把刷新透传给底层的 ResponseWriter。
//
// **流式响应要求这个方法本身存在**：connect-go 是**直接做接口断言**去取
// http.Flusher 的（`responseWriter.(http.Flusher)`，见它 protocol.go 的
// newStreamingResponseWriter），而不是走 http.ResponseController——因此下面那个
// Unwrap 帮不上忙，包装类型必须自己实现 Flush。少了它的表现是**流式方法一律
// Internal**："*server.statusRecorder does not implement http.Flusher"，
// 而同一个服务上的 unary 方法完全看不出来（它的接入约定只覆盖到这条形状）。
//
// 底层不是 Flusher 时**什么都不做**：那种 writer 上本来就没有可刷的东西，而让
// 断言失败会把 connect-go 变成"拒绝服务"——它宁可我们什么也不做。
func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap 让 http.ResponseController 能找到被包装的 ResponseWriter，
// 从而保住 Flusher 等可选接口。
//
// 它是给**用 ResponseController 的调用方**（以及 Go 标准库的新式接口协商）用的。
// 光有它不够：见上面 Flush 的说明。
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// authMiddleware 在 HTTP 层完成认证。
//
// 为什么认证不放在 Connect 拦截器里：拦截器在请求体读取并解压**之后**才执行，
// 把认证放那里意味着未认证的请求也会先被完整读一遍。放在 HTTP 层可以在
// 读取任何字节之前拒绝，connect 官方也这样建议。
//
// 拒绝时用 connect.ErrorWriter 写出错误：它按请求的 Content-Type 识别协议，
// 对 Connect / gRPC / gRPC-Web 分别编码（gRPC 走 trailer）。
// 没有它，中间件写出的 JSON 会被 grpc-go 客户端当成传输层故障，
// CLI 就拿不到正确的退出码了。
type authMiddleware struct {
	authn       interceptor.Authenticator
	errorWriter *connect.ErrorWriter
	logger      *zap.Logger
}

func (m *authMiddleware) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if isInfraProcedure(path) || isBrowserEntry(path) {
			next.ServeHTTP(w, r)
			return
		}

		rule, err := rbac.Resolve(path)
		if err != nil {
			// **"这个地址不是 RPC 方法"与"方法漏写注解"是两回事**（见
			// docs/design/rbac/server-permissions.md 的"拒绝语义"）。前者是
			// 调用方把地址打错了——扫描器、拼错的路径、直接访问根路径都算；
			// 后者的判据是"方法存在、注解不在"，那才是服务端缺陷。
			//
			// 混成一个码的代价很具体：一次地址打错会以"服务端方法注解缺失"
			// 的名义回 500，排障的人于是去找一个并不存在的漏写注解。
			if errors.Is(err, rbac.ErrUnknownProcedure) {
				m.reject(w, r, interceptor.RejectUnknownProcedure(path))
				return
			}
			m.reject(w, r, interceptor.DenyByAnnotation(path, err.Error()))
			return
		}
		switch rule.Kind {
		case rbac.KindDenied:
			m.reject(w, r, interceptor.DenyByAnnotation(path, rule.Reason))
			return
		case rbac.KindPublic:
			// 公开方法**不要求**认证，但只要带了凭证，仍尽力识别主体。
			//
			// 需要它的只有遥测上报（ReportEvents）：它既要允许匿名（登录页上的失败
			// 发生在拿到会话之前），又要在已登录时把事件归到主体上并按主体限流。
			// 认证结果在这里是"锦上添花"，因此**失败一律忽略**：
			//   - 公开方法本就允许匿名，一次凭证问题不该让它失效；
			//   - 把失败升级成拒绝，等于让一个过期凭证把登录入口也一起锁死，
			//     而"登录失败"正是这个入口要记录的场景。
			//
			// 这里只影响"主体在不在 context 里"，不改变任何一次判定：公开方法的
			// 判定在拦截器里已经返回，本分支根本不参与。
			if subject, err := m.authn.Authenticate(r.Context(), r.Header); err == nil {
				r = r.WithContext(interceptor.WithSubject(r.Context(), subject))
			}
			next.ServeHTTP(w, r)
			return
		}

		subject, err := m.authn.Authenticate(r.Context(), r.Header)
		if err != nil {
			m.reject(w, r, interceptor.RejectAuthFailure(err))
			return
		}
		// 主体放入 context 后交给 Connect handler，
		// 鉴权拦截器在同一 context 上读取它。
		next.ServeHTTP(w, r.WithContext(interceptor.WithSubject(r.Context(), subject)))
	})
}

// httpStatusFor 把 Connect 错误码映射为普通 HTTP 状态码。
//
// 只用于**非 RPC 请求**的兜底响应；RPC 客户端看到的错误形状由
// ErrorWriter 决定，不经过这里。
//
// 映射与 connect-go 自己的规则（protocol_connect.go 的 connectCodeToHTTP）
// 保持一致，只在一处**刻意不同**：未实现在这里对应 404 而不是 501。这条路径上
// 的错误码来自"这个地址不是一个 RPC 方法"——浏览器与扫描器问的是一个不存在的
// 地址，标准库与反向代理对它的回答都是 404；501 会被读成"服务端不支持这个
// 功能"，而真实结论只是"没有这个页面"，它还会让外部监控把一次扫描算成服务端
// 故障。
func httpStatusFor(code connect.Code) int {
	switch code {
	case connect.CodeUnauthenticated:
		return http.StatusUnauthorized
	case connect.CodePermissionDenied:
		return http.StatusForbidden
	case connect.CodeNotFound, connect.CodeUnimplemented:
		return http.StatusNotFound
	case connect.CodeUnavailable:
		return http.StatusServiceUnavailable
	case connect.CodeInvalidArgument:
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// reject 按客户端所用协议写出错误。
//
// ErrorWriter 处理不了非 RPC 请求（IsSupported 返回 false）时，
// 退回普通 HTTP 错误——这类请求本来就不是 RPC 调用方发的。
func (m *authMiddleware) reject(w http.ResponseWriter, r *http.Request, err error) {
	if m.errorWriter.IsSupported(r) {
		if writeErr := m.errorWriter.Write(w, r, err); writeErr != nil {
			m.logger.Error("写出拒绝响应失败",
				zap.String("path", r.URL.Path), zap.Error(writeErr))
		}
		return
	}
	// 非 RPC 请求（浏览器直连路径、探针等）没有协议可依，退回普通 HTTP 错误。
	code := connect.CodeOf(err)
	message := err.Error()
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		message = connectErr.Message()
	}
	http.Error(w, message, httpStatusFor(code))
}
