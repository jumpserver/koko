package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jumpserver/koko/sdk-go/common"
)

func TestReportSessionCommandAmount(t *testing.T) {
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]any
		if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/terminal/sessions/s1/" || json.NewDecoder(r.Body).Decode(&data) != nil {
			t.Error("invalid session update")
		}
		if data["command_amount"] == float64(0) {
			if data["is_finished"] != true || data["date_end"] != "1970-01-01 00:00:01 +0000" {
				t.Errorf("invalid close: %v", data)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"s1","is_finished":true,"has_command":false}`))
			return
		}
		if len(data) != 1 || data["command_amount"] != float64(3) {
			t.Errorf("invalid correction: %v", data)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer core.Close()
	client, err := NewAuthJMService(JMSCoreHost(core.URL))
	if err != nil {
		t.Fatal(err)
	}
	if s, _, err := client.ReportSessionCommandAmount("s1", 0, new(common.ParseUnixTime(1))); err != nil || s.ID != "s1" {
		t.Fatalf("close failed: %v", err)
	}
	if _, resp, err := client.ReportSessionCommandAmount("s1", 3, nil); err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatal("correction did not return the retry status")
	}
}

func TestSessionCountRequiresConfirmation(t *testing.T) {
	for _, tc := range []struct {
		id   string
		body string
	}{
		{"wrong", `{"id":"other","is_finished":true,"has_command":true}`},
		{"open", `{"id":"open","is_finished":false,"has_command":true}`},
		{"empty", `{"id":"empty","is_finished":true,"has_command":false}`},
		{"lower", `{"id":"lower","is_finished":true,"has_command":true,"command_amount":1}`},
		{"error", `{"id":"error","is_finished":true,"has_command":true,"code":"invalid"}`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer core.Close()
			client, err := NewAuthJMService(JMSCoreHost(core.URL))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := client.ReportSessionCommandAmount(tc.id, 2, new(common.NewNowUTCTime())); err == nil {
				t.Fatal("unconfirmed close accepted")
			}
		})
	}
}
