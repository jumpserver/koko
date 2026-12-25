package lion

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/sessions"

	"github.com/jumpserver/koko/pkg/config"
)

func TestDeriveLionCookieKeysSharing(t *testing.T) {
	cfgA := config.Config{SessionCookieSecret: "cluster-secret"}
	authA, encA := deriveLionCookieKeys(cfgA)
	authB, encB := deriveLionCookieKeys(cfgA)
	if !bytes.Equal(authA, authB) || !bytes.Equal(encA, encB) {
		t.Fatal("identical config must derive identical Lion cookie keys")
	}
	if bytes.Equal(authA, encA) {
		t.Fatal("authKey and encKey must be domain-separated")
	}

	storeA := sessions.NewCookieStore(authA, encA)
	storeB := sessions.NewCookieStore(authB, encB)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	sess, err := storeA.New(req, "lion-session")
	if err != nil {
		t.Fatal(err)
	}
	sess.Values["uid"] = "user-1"
	if err := sess.Save(req, rec); err != nil {
		t.Fatal(err)
	}

	reqB := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		reqB.AddCookie(c)
	}
	got, err := storeB.Get(reqB, "lion-session")
	if err != nil || got.IsNew || got.Values["uid"] != "user-1" {
		t.Fatalf("peer CookieStore failed to verify cookie: err=%v isNew=%v uid=%v", err, got.IsNew, got.Values["uid"])
	}

	reqWrong := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		reqWrong.AddCookie(c)
	}
	authWrong, encWrong := deriveLionCookieKeys(config.Config{SessionCookieSecret: "other-secret"})
	storeWrong := sessions.NewCookieStore(authWrong, encWrong)
	if _, err := storeWrong.Get(reqWrong, "lion-session"); err == nil {
		t.Fatal("mismatched secret must reject signed cookie")
	}
}
