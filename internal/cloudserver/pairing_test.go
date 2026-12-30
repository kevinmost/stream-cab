package cloudserver

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// pairTestPC pairs a PC with a cab, as the installer and an admin do, and returns its token.
func pairTestPC(t *testing.T, baseURL string, admin *http.Client, arcade, cabID string) string {
	t.Helper()
	post := func(cl *http.Client, path, body string, out any) {
		t.Helper()
		resp, err := cl.Post(baseURL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s = %d %s", path, resp.StatusCode, raw)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
	var started struct{ Code, Secret string }
	post(http.DefaultClient, "/daemon/v1/pair/start", "{}", &started)
	post(admin, "/api/arcades/"+arcade+"/admin/cabs/"+cabID+"/pair", `{"code":"`+started.Code+`"}`, &struct{}{})
	var paired struct {
		CabToken string `json:"cab_token"`
	}
	post(http.DefaultClient, "/daemon/v1/pair/finish", `{"secret":"`+started.Secret+`"}`, &paired)
	return paired.CabToken
}
