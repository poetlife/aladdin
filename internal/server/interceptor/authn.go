package interceptor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/poetlife/aladdin/internal/rbac"
)

// HeaderScope 是作用域在请求头中的名字。
//
// 小写是刻意的：gRPC 的 metadata 键必须全小写，而 http.Header.Get
// 会做大小写规范化，因此同一个常量对 Connect 与 gRPC 两条路径都成立。
const HeaderScope = "aladdin-scope"

// HeaderAuthorization 是凭证在请求头中的名字。理由同上。
const HeaderAuthorization = "authorization"

// 认证失败的两类原因。它们都映射到 Unauthenticated，
// 但在日志中必须可区分：一类是调用方没带凭证，另一类是带了但无效。
var (
	// ErrNoCredential 表示请求未携带任何凭证。
	ErrNoCredential = errors.New("请求未携带凭证")
	// ErrInvalidCredential 表示凭证存在但无法解析或已失效。
	ErrInvalidCredential = errors.New("凭证无效或已失效")

	// ErrStoreUnavailable 表示认证所依赖的存储不可用。
	//
	// 它与上面两个**不是一类**：那两个是"这份凭证不成立"，这个是"我们这边
	// 出问题了"。混为一谈会把一次数据库故障表现成一次全站登录失效——
	// 客户端会引导所有人重新登录，而重新登录同样失败，运维看到的是
	// "大家都登不上了"，于是去查认证配置（见 docs/design/identity/session-token.md）。
	ErrStoreUnavailable = errors.New("认证存储不可用")
)

// Authenticator 从请求头中确认主体。
//
// 实现只负责认证（你是谁）：解析凭证、校验签名与有效期。
// 它**不得**做任何权限判断——那是 Engine 的职责。
//
// 它由 HTTP 中间件调用，而不是由 Connect 拦截器调用：
// Connect 的拦截器在请求体读取并解压之后才执行，把认证放在那里意味着
// 未认证的请求也会先被完整读一遍（见 docs/design/rbac/server-permissions.md）。
type Authenticator interface {
	Authenticate(ctx context.Context, header http.Header) (rbac.Subject, error)
}

// TokenAuthenticator 是按不透明 token 查表认证的实现。
//
// 它只服务**有界的、运维配置的**凭证集合：机器凭证（CLI、CI、服务账号）
// 与开发种子注入的开发凭证。集合有界是它的前提——查它是一次内存查找，
// 不会碰到库。人的会话凭证不在这里：那是无界的，必须查存储
// （见 docs/design/identity/session-token.md）。
//
// 它自己不构成完整的认证路径：请求凭证先查它、再落回会话存储，
// 那个次序由 internal/server 的认证入口决定。
type TokenAuthenticator struct {
	// Tokens 是 token 到主体的映射。
	Tokens map[string]rbac.Subject
}

// NewTokenAuthenticator 构造一个空的 token 认证器。
func NewTokenAuthenticator() *TokenAuthenticator {
	return &TokenAuthenticator{Tokens: map[string]rbac.Subject{}}
}

// Add 登记一个 token 及其对应主体。
func (a *TokenAuthenticator) Add(token string, subject rbac.Subject) {
	a.Tokens[token] = subject
}

// Lookup 按 token 取出主体。
//
// 它给"先查机器凭证、再落回会话存储"的认证入口用：先查有界的这一侧，
// 不命中才值得去碰存储。
func (a *TokenAuthenticator) Lookup(token string) (rbac.Subject, bool) {
	subject, ok := a.Tokens[token]
	return subject, ok
}

// Authenticate 实现 Authenticator。
func (a *TokenAuthenticator) Authenticate(_ context.Context, header http.Header) (rbac.Subject, error) {
	token, err := BearerToken(header)
	if err != nil {
		return rbac.Subject{}, err
	}
	subject, ok := a.Lookup(token)
	if !ok {
		return rbac.Subject{}, ErrInvalidCredential
	}
	return subject, nil
}

// BearerToken 从请求头中取出 Bearer token。
func BearerToken(header http.Header) (string, error) {
	raw := strings.TrimSpace(header.Get(HeaderAuthorization))
	if raw == "" {
		return "", ErrNoCredential
	}
	// 允许直接传 token，也允许标准的 "Bearer <token>"。
	if after, ok := strings.CutPrefix(raw, "Bearer "); ok {
		raw = strings.TrimSpace(after)
	}
	if raw == "" {
		return "", ErrInvalidCredential
	}
	return raw, nil
}

// ScopeFromHeader 从请求头读取调用方声明的作用域。
func ScopeFromHeader(header http.Header) (rbac.Scope, bool) {
	values := header.Values(HeaderScope)
	if len(values) == 0 || values[0] == "" {
		return "", false
	}
	return rbac.Scope(values[0]), true
}

// subjectCtxKey 是主体在 context 中的键。
type subjectCtxKey struct{}

var subjectKey = subjectCtxKey{}

// subjectSinkCtxKey 是请求级主体载体的键。
type subjectSinkCtxKey struct{}

var subjectSinkKey = subjectSinkCtxKey{}

// SubjectSink 是请求级的**可变**主体载体。
//
// 主体本身放在 context 里（见 WithSubject），而 context 不可变：内层中间件用
// `r.WithContext` 换出子 context 之后，外层手里那个 ctx 就看不到它。偏偏请求
// 留痕是外层写的——它要回答"这次调用是谁发的"，却只能看到进入认证之前的那份
// context。于是一个只放指针的载体补上这一步：外层放进 context，内层认证成功时
// 由 WithSubject 顺手回填。
//
// 它**只服务于留痕**，不是判定的来源：判定读的仍然是 context 里那个主体
// （见 SubjectFromContext）。加了这把锁是因为一个请求里可能有多条 goroutine
// 读到同一个载体，而"日志里少一个字段"不值得用数据竞争去换。
type SubjectSink struct {
	mu      sync.Mutex
	subject rbac.Subject
	filled  bool
}

// NewSubjectSink 构造一个空的请求级载体。
func NewSubjectSink() *SubjectSink { return &SubjectSink{} }

// WithSubjectSink 把一个请求级载体放进 context。
//
// 由最外层（留痕）中间件放一次；其余层只通过 WithSubject 隐式回填。
func WithSubjectSink(ctx context.Context) context.Context {
	return context.WithValue(ctx, subjectSinkKey, NewSubjectSink())
}

// SubjectSinkFromContext 取回请求级载体。
func SubjectSinkFromContext(ctx context.Context) (*SubjectSink, bool) {
	sink, ok := ctx.Value(subjectSinkKey).(*SubjectSink)
	return sink, ok
}

// Subject 取回最近一次回填的主体。
func (s *SubjectSink) Subject() (rbac.Subject, bool) {
	if s == nil {
		return rbac.Subject{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subject, s.filled
}

func (s *SubjectSink) fill(subject rbac.Subject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subject = subject
	s.filled = true
}

// WithSubject 把已确认的主体放入 context。
//
// 由 HTTP 中间件调用一次；鉴权拦截器只读取，不写入。
//
// 它同时回填请求级载体（存在时），因此**任何**一处放主体的地方都会顺带被
// 请求留痕看到，不需要调用点自己记得去补一次留痕。
func WithSubject(ctx context.Context, subject rbac.Subject) context.Context {
	if sink, ok := SubjectSinkFromContext(ctx); ok {
		sink.fill(subject)
	}
	return context.WithValue(ctx, subjectKey, subject)
}

// SubjectFromContext 取回当前请求的主体。
func SubjectFromContext(ctx context.Context) (rbac.Subject, bool) {
	s, ok := ctx.Value(subjectKey).(rbac.Subject)
	return s, ok
}
