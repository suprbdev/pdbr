package e2e

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/suprbdev/pdbr"
	"github.com/suprbdev/pdbr/internal/config"
)

const embedSecret = "embed-secret-embed-secret-embed!"

func embedToken(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(embedSecret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestEmbeddingIdentity: a custom route authenticates a request as the API
// does and runs SQL as its role.
func TestEmbeddingIdentity(t *testing.T) {
	url := os.Getenv("PDBR_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PDBR_TEST_DATABASE_URL not set; run `make test-e2e`")
	}
	cfg := config.DefaultConfig()
	cfg.Database.URL = url
	cfg.Server.BasePath = "/api"
	cfg.Auth.Mode = "jwt"
	cfg.Auth.JWT.Secret = embedSecret
	cfg.Roles.Switch = true
	cfg.Roles.Anonymous = "anonymous"
	cfg.Roles.Allowed = []string{"app_user"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	app := pdbr.New(cfg)
	t.Cleanup(app.Close)
	ctx := context.Background()
	if err := app.RunAs(ctx, pdbr.Identity{Role: "app_user"}, nil); !errors.Is(err, pdbr.ErrNotConnected) {
		t.Errorf("RunAs before Handler: %v", err)
	}
	h, err := app.Handler(ctx)
	if err != nil {
		t.Fatal(err)
	}
	request := func(bearer string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		return r
	}
	hour := time.Now().Add(time.Hour).Unix()

	visible := func(id pdbr.Identity) (who string, posts int) {
		t.Helper()
		if err := app.RunAs(ctx, id, func(q pdbr.Querier) error {
			return q.QueryRow(ctx, `SELECT concat_ws('|', current_user, current_setting('jwt.claims.user_id', true)),
				count(*) FROM posts`).Scan(&who, &posts)
		}); err != nil {
			t.Fatal(err)
		}
		return who, posts
	}
	anon, err := app.Authenticate(request(""))
	if err != nil {
		t.Fatal(err)
	}
	who, public := visible(anon)
	if !strings.HasPrefix(who, "anonymous") {
		t.Errorf("anonymous ran as %q", who)
	}
	user, err := app.Authenticate(request(embedToken(t, jwt.MapClaims{"role": "app_user", "user_id": 1, "exp": hour})))
	if err != nil {
		t.Fatal(err)
	}
	var drafts int
	if err := app.Pool().QueryRow(ctx, `SELECT count(*) FROM posts WHERE NOT published AND author_id = 1`).Scan(&drafts); err != nil {
		t.Fatal(err)
	}
	if who, own := visible(user); who != "app_user|1" || drafts == 0 || own != public+drafts {
		t.Errorf("ran as %q seeing %d posts, want %d public and %d drafts", who, own, public, drafts)
	}
	if err := app.RunAs(ctx, pdbr.Identity{}, nil); !errors.Is(err, pdbr.ErrNoRole) {
		t.Errorf("identity without a role: %v", err)
	}

	for name, tc := range map[string]struct {
		bearer string
		status int
		code   string
	}{
		"expired":          {embedToken(t, jwt.MapClaims{"role": "app_user", "exp": hour - 7200}), http.StatusUnauthorized, "invalid_token"},
		"role not allowed": {embedToken(t, jwt.MapClaims{"role": "pdbr", "exp": hour}), http.StatusForbidden, "role_not_allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := app.Authenticate(request(tc.bearer))
			var ae *pdbr.AuthError
			if !errors.As(err, &ae) || ae.Status != tc.status || ae.Code != tc.code {
				t.Fatalf("err = %#v", err)
			}
			got, want := httptest.NewRecorder(), httptest.NewRecorder()
			pdbr.WriteAuthError(got, request(""), err)
			h.ServeHTTP(want, request(tc.bearer))
			if got.Code != want.Code || got.Body.String() != want.Body.String() ||
				got.Header().Get("WWW-Authenticate") != want.Header().Get("WWW-Authenticate") {
				t.Errorf("got  %d %v %s\nwant %d %v %s", got.Code, got.Header(), got.Body, want.Code, want.Header(), want.Body)
			}
		})
	}
}
