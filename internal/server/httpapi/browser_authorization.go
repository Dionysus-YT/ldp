package httpapi

import (
	"context"

	"ldp/internal/server/identity"
)

// browserActorContextKey 只能由已认证浏览器入口赋值，浏览器请求字段不能覆盖。
type browserActorContextKey struct{}

func (s *Server) authorizeExpertConfiguration(ctx context.Context, required bool) error {
	if !required {
		return nil
	}
	p, ok := ctx.Value(browserActorContextKey{}).(identity.Principal)
	if !ok {
		return identity.ErrDenied
	}
	return identity.Can(ctx, s.authorizer, p, identity.ScopeExpertConfiguration, "platform")
}
