package middleware

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/momaek/tolato/server/internal/model"
)

func TestValidForWantsASecondFactor(t *testing.T) {
	u := &model.User{ID: "u", SessionEpoch: 3}
	for method, want := range map[string]bool{
		AuthMethodTOTP:     true,
		AuthMethodOIDCTOTP: true,
		"oidc":             false, // what single sign-on alone used to give
		"pwd":              false,
		"":                 false,
	} {
		if got := (&Claims{UserID: "u", AuthMethod: method, Epoch: 3}).ValidFor(u); got != want {
			t.Errorf("method %q: valid = %v", method, got)
		}
		if (&Claims{UserID: "u", AuthMethod: method, Epoch: 2}).ValidFor(u) {
			t.Errorf("method %q: an ended session is valid", method)
		}
	}
}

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
