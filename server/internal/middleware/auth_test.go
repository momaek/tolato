package middleware

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/momaek/tolato/server/internal/model"
)

func TestParseTokenStringPinsAlgorithmAndIssuer(t *testing.T) {
	old := JWTSecret
	JWTSecret = "test-jwt"
	defer func() { JWTSecret = old }()

	good, _, err := GenerateToken(&model.User{ID: "u"}, AuthMethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := ParseTokenString(good); err != nil || c.UserID != "u" {
		t.Fatalf("our own token was refused: %+v %v", c, err)
	}

	sign := func(m jwt.SigningMethod, key any, issuer string) string {
		s, err := jwt.NewWithClaims(m, &Claims{UserID: "u", AuthMethod: AuthMethodTOTP, RegisteredClaims: jwt.RegisteredClaims{
			Issuer: issuer, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, token := range map[string]string{
		"another HMAC":   sign(jwt.SigningMethodHS512, []byte(JWTSecret), "tolato"),
		"no signature":   sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, "tolato"),
		"another issuer": sign(jwt.SigningMethodHS256, []byte(JWTSecret), "someone-else"),
		"no issuer":      sign(jwt.SigningMethodHS256, []byte(JWTSecret), ""),
	} {
		if _, err := ParseTokenString(token); err == nil {
			t.Errorf("accepted a token with %s", name)
		}
	}
}
