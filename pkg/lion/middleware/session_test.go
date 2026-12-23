package middleware

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/sessions"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestCookieSessionAuth(t *testing.T) {
	var lookups atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		if r.URL.Path != "/api/v1/users/users/user-id/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"user-id"}`))
	}))
	defer core.Close()
	api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	store := sessions.NewCookieStore([]byte("0123456789abcdef0123456789abcdef"))
	cookie := func(userID any) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		s, err := store.New(r, config.GinSessionName)
		if err != nil {
			t.Fatal(err)
		}
		s.Values[config.GinSessionKey] = userID
		w := httptest.NewRecorder()
		if err = s.Save(r, w); err != nil {
			t.Fatal(err)
		}
		return w.Result().Cookies()[0].Value
	}
	valid := cookie("user-id")
	router := gin.New()
	router.Use(GinSessionAuth(store))
	router.GET("/public", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.GET("/private", SessionAuth(api), func(c *gin.Context) {
		if c.MustGet(config.GinCtxUserKey).(*model.User).ID != "user-id" {
			t.Error("authenticated user was not passed to the handler")
		}
		c.Status(http.StatusNoContent)
	})
	for _, tc := range []struct {
		name, path, cookie string
		status             int
		lookups            int32
	}{
		{"valid", "/private", valid, http.StatusNoContent, 1},
		{"missing", "/private", "", http.StatusForbidden, 0},
		{"tampered", "/private", valid + "tampered", http.StatusForbidden, 0},
		{"invalid user ID", "/private", cookie(42), http.StatusForbidden, 0},
		{"unknown user", "/private", cookie("deleted-user"), http.StatusForbidden, 1},
		{"public", "/public", valid + "tampered", http.StatusNoContent, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: config.GinSessionName, Value: tc.cookie})
			}
			before := lookups.Load()
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.status || lookups.Load()-before != tc.lookups {
				t.Fatalf("status = %d, user lookups = %d", w.Code, lookups.Load()-before)
			}
			if w.Header().Get("Set-Cookie") != "" {
				t.Fatal("authentication unexpectedly rewrote the session cookie")
			}
		})
	}
}
