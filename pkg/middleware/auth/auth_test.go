package auth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wrouesnel/reverse_exporter/pkg/config"
	"github.com/wrouesnel/reverse_exporter/pkg/middleware/auth"
)

func TestBasicAuth(t *testing.T) {
	t.Parallel()

	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	handler := auth.SetupAuthHandler(&config.AuthConfig{
		BasicAuthCredentials: []config.BasicAuthConfig{{Username: "will", Password: "password"}},
	}, next)

	cases := []struct {
		name     string
		setAuth  bool
		user     string
		password string
		want     int
	}{
		{name: "no credentials", want: http.StatusUnauthorized},
		{name: "unknown user", setAuth: true, user: "nobody", password: "password", want: http.StatusUnauthorized},
		{name: "wrong password", setAuth: true, user: "will", password: "nope", want: http.StatusUnauthorized},
		{name: "valid", setAuth: true, user: "will", password: "password", want: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tc.setAuth {
				req.SetBasicAuth(tc.user, tc.password)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("got status %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("401 without WWW-Authenticate header")
			}
		})
	}
}

func TestNoAuthPassesThrough(t *testing.T) {
	t.Parallel()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	for name, cfg := range map[string]*config.AuthConfig{
		"no auth section":  nil,
		"empty basic_auth": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			auth.SetupAuthHandler(cfg, next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusTeapot {
				t.Fatalf("got %d", rec.Code)
			}
		})
	}
}
