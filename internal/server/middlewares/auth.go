// Package middlewares는 Fiber 애플리케이션에서 사용하는 공통 및 커스텀 미들웨어를 제공합니다.
package middlewares

import (
	"strconv"
	"uuid"

	jwtware "github.com/gofiber/contrib/v3/jwt"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/gofiber/fiber/v3/log"
	"github.com/golang-jwt/jwt/v5"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
)

const currentUserKey = "current-user"

// JWTAuthMiddleware는 JWT 서명과 만료 시간을 검증합니다.
func JWTAuthMiddleware(cfg config.AuthConfig) fiber.Handler {
	return jwtware.New(jwtware.Config{
		SigningKey:   jwtware.SigningKey{Key: []byte(cfg.JWT.Secret)},
		ErrorHandler: func(_ fiber.Ctx, _ error) error { return fiber.ErrUnauthorized },
		SuccessHandler: func(ctx fiber.Ctx) error {
			exp, err := jwtware.FromContext(ctx).Claims.GetExpirationTime()
			if err != nil || exp == nil {
				return fiber.ErrUnauthorized
			}
			return ctx.Next()
		},
		Extractor: extractors.Chain(
			extractors.FromAuthHeader("Bearer"),
			extractors.FromCookie(types.CookieAcessToken),
		),
	})
}

func UserMiddleware(store *services.UserStore) fiber.Handler {
	return func(ctx fiber.Ctx) error {
		token := jwtware.FromContext(ctx)
		if token == nil {
			return fiber.ErrUnauthorized
		}
		subject, err := token.Claims.GetSubject()
		if err != nil {
			return fiber.ErrUnauthorized
		}
		id, err := uuid.Parse(subject)
		if err != nil {
			return fiber.ErrUnauthorized
		}
		user, err := store.ByID(id)
		if err != nil || user.Disabled {
			return fiber.ErrUnauthorized
		}
		claims, ok := token.Claims.(jwt.MapClaims)
		if !ok {
			return fiber.ErrUnauthorized
		}
		version, ok := claims["sessionVersion"].(string)
		if !ok || version != strconv.FormatUint(user.SessionVersion, 10) {
			return fiber.ErrUnauthorized
		}
		ctx.Locals(currentUserKey, user)
		return ctx.Next()
	}
}

func CurrentUser(ctx fiber.Ctx) (services.User, bool) {
	user, ok := ctx.Locals(currentUserKey).(services.User)
	return user, ok
}

func AdminOnly(ctx fiber.Ctx) error {
	user, ok := CurrentUser(ctx)
	if !ok {
		return fiber.ErrUnauthorized
	}
	if user.Role != types.RoleAdmin {
		return fiber.ErrForbidden
	}
	return ctx.Next()
}

type auditDriveKey struct{}

func SetAuditDrive(ctx fiber.Ctx, id uuid.UUID) {
	ctx.Locals(auditDriveKey{}, id.String())
}

func Audit(store *services.UserStore) fiber.Handler {
	return func(ctx fiber.Ctx) error {
		err := ctx.Next()
		if ctx.Method() == fiber.MethodGet {
			return err
		}
		user, ok := CurrentUser(ctx)
		if !ok {
			return err
		}
		status := ctx.Response().StatusCode()
		if fiberErr, ok := err.(*fiber.Error); ok {
			status = fiberErr.Code
		}
		drive, _ := ctx.Locals(auditDriveKey{}).(string)
		if recordErr := store.RecordEvent(user, ctx.Route().Name, status, drive); recordErr != nil {
			log.Errorf("failed to record user event: %v", recordErr)
		}
		return err
	}
}
