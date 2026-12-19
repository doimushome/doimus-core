package api

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/golang-jwt/jwt/v5"
)

func TestJWTMiddlewareRequiresValidToken(t *testing.T) {
	const secret = "test-secret"
	auth := newAuthState()

	app := fiber.New()
	app.Get("/protected", jwtMiddleware(secret, auth), func(c *fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	// No Authorization header.
	resp, err := app.Test(httptest.NewRequest("GET", "/protected", nil))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("missing token: status = %d; want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}

	// Malformed header.
	req := httptest.NewRequest("GET", "/protected", nil)
	req.Header.Set("Authorization", "Token abc")
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("malformed header: status = %d; want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}

	// Valid HS256 token signed with the server secret.
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "tester",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	signed, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	req = httptest.NewRequest("GET", "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("valid token: status = %d; want %d", resp.StatusCode, fiber.StatusOK)
	}
}

func TestJWTMiddlewareRejectsWrongSecret(t *testing.T) {
	auth := newAuthState()

	app := fiber.New()
	app.Get("/protected", jwtMiddleware("server-secret", auth), func(c *fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "tester",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	signed, err := token.SignedString([]byte("different-secret"))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	req := httptest.NewRequest("GET", "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("wrong secret: status = %d; want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}
}
