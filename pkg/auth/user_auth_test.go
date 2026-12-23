package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jumpserver/koko/sdk-go/httplib"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestAuthenticateSSHMFAChoices(t *testing.T) {
	for _, tc := range []struct {
		name    string
		choices []string
		want    []string
	}{
		{"OTP and passkey", []string{"otp", "passkey"}, []string{"otp"}},
		{"passkey only", []string{"PASSKEY"}, nil},
		{"mixed choices", []string{"email", "Face", "Passkey", "OTP"}, []string{"email", "OTP"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(service.AuthResponse{
					Err: ErrMFARequired, Data: service.DataResponse{Choices: tc.choices},
				})
			}))
			defer core.Close()
			httpClient, err := httplib.NewClient(core.URL, 0)
			if err != nil {
				t.Fatal(err)
			}
			client := UserAuthClient{
				UserClient: service.NewUserClient(service.UserClientHttpClient(httpClient),
					service.UserClientSvcSignKey(model.AccessKey{Secret: "0123456789abcdef"})),
				authOptions: make(map[string]authOptions),
			}
			_, status := client.Authenticate(t.Context())
			if got := client.GetMFAOptions(); status != authMFARequired || !slices.Equal(got, tc.want) {
				t.Fatalf("got status %v, choices %v; want MFA required, choices %v", status, got, tc.want)
			}
		})
	}
}
