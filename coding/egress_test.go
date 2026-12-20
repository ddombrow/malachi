package coding

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
)

func TestCredentialSettings(t *testing.T) {
	t.Setenv("MALACHI_TEST_TOKEN", "s3cret")
	s := &Settings{}
	s.Sandbox.Credentials = []CredentialSetting{
		{Host: "github.com", Basic: "x-access-token", Value: "${MALACHI_TEST_TOKEN}", Methods: []string{"GET", "POST"}, Paths: []string{"/me/app.git/"}},
		{Host: "api.github.com", Header: "Authorization", Value: "Bearer ${MALACHI_TEST_TOKEN}", Env: "GH_TOKEN"},
		{Host: "uploads.github.com", Header: "Authorization", Value: "Bearer ${MALACHI_TEST_TOKEN}", Env: "GH_TOKEN"},
	}
	creds, env, err := s.credentials()
	if err != nil {
		t.Fatal(err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:s3cret"))
	if creds[0].Header != "Authorization" || creds[0].Value != want || creds[1].Value != "Bearer s3cret" {
		t.Fatalf("credentials %+v", creds)
	}
	if !slices.Equal(env, []string{"GH_TOKEN=" + CredentialStandIn}) {
		t.Fatalf("stand-ins %q", env)
	}
	for _, bad := range []CredentialSetting{
		{Host: "h", Basic: "a:b", Value: "v"},
		{Host: "h", Header: "X", Value: "v", Env: "GH-TOKEN"},
		{Host: "h", Header: "X", Value: "v", Env: "HTTPS_PROXY"},
		{Host: "h", Header: "X", Value: "v", Env: "SSL_CERT_FILE"},
		{Host: "h", Value: "v"},
	} {
		s.Sandbox.Credentials = []CredentialSetting{bad}
		if _, _, err := s.credentials(); err == nil {
			t.Errorf("%+v passed", bad)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("an error shows the value: %v", err)
		}
	}
}
