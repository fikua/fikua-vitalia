package config

import (
	"strings"
	"testing"
)

func minimalEnv(extra map[string]string) map[string]string {
	m := map[string]string{
		"VITALIA_ADAPTER_BASE_URL": "https://adapter.example.test",
		"VITALIA_DATABASE_URL":     "postgres://u:p@localhost/db",
		"VITALIA_WEBHOOK_SECRET":   strings.Repeat("s", 32),
		"VITALIA_UI_USER":          "u",
		"VITALIA_UI_PASSWORD":      "p",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestLoadEnvLabel(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
		wantErr           bool
	}{
		{"empty", "", "", false},
		{"valid", "DEV", "DEV", false},
		{"trimmed", "  stg-2 ", "stg-2", false},
		{"too long", strings.Repeat("A", 17), "", true},
		{"invalid characters", "DE V!", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(envOf(minimalEnv(map[string]string{"VITALIA_ENV_LABEL": tc.value})))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "VITALIA_ENV_LABEL") {
					t.Fatalf("expected an env label error, got %v", err)
				}
				return
			}
			if err != nil || c.EnvLabel != tc.want {
				t.Fatalf("label = %q, err = %v", c.EnvLabel, err)
			}
		})
	}
}

func TestLoadDirectoryKinds(t *testing.T) {
	// Authentik is the default and needs the token.
	c, err := Load(envOf(minimalEnv(map[string]string{"VITALIA_DIRECTORY_URL": "https://auth.example.test", "VITALIA_DIRECTORY_TOKEN": "tok"})))
	if err != nil || c.DirectoryKind != "authentik" || c.DirectoryToken != "tok" || c.DirectoryGroup != "Vitalia Médicos" {
		t.Fatalf("authentik = %+v, %v", c, err)
	}
	if _, err := Load(envOf(minimalEnv(map[string]string{"VITALIA_DIRECTORY_URL": "https://auth.example.test"}))); err == nil || !strings.Contains(err.Error(), "VITALIA_DIRECTORY_TOKEN") {
		t.Fatalf("authentik without token: %v", err)
	}

	// Keycloak needs realm and client secret, not the token.
	kc := map[string]string{"VITALIA_DIRECTORY_KIND": "keycloak", "VITALIA_DIRECTORY_URL": "http://keycloak:8080/"}
	_, err = Load(envOf(minimalEnv(kc)))
	if err == nil || !strings.Contains(err.Error(), "VITALIA_DIRECTORY_REALM") || !strings.Contains(err.Error(), "VITALIA_DIRECTORY_CLIENT_SECRET") || strings.Contains(err.Error(), "VITALIA_DIRECTORY_TOKEN") {
		t.Fatalf("keycloak without realm and secret: %v", err)
	}
	kc["VITALIA_DIRECTORY_REALM"], kc["VITALIA_DIRECTORY_CLIENT_SECRET"] = "fikua", "s3cret"
	c, err = Load(envOf(minimalEnv(kc)))
	if err != nil || c.DirectoryKind != "keycloak" || c.DirectoryRealm != "fikua" || c.DirectoryClientID != "vitalia-directory" ||
		c.DirectoryClientSecret != "s3cret" || c.DirectoryURL.String() != "http://keycloak:8080" {
		t.Fatalf("keycloak = %+v, %v", c, err)
	}

	// An unknown kind is an error.
	kc["VITALIA_DIRECTORY_KIND"] = "ldap"
	if _, err := Load(envOf(minimalEnv(kc))); err == nil || !strings.Contains(err.Error(), "VITALIA_DIRECTORY_KIND") {
		t.Fatalf("unknown kind: %v", err)
	}
}
