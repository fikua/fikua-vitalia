package web_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fikua/fikua-vitalia/internal/web"
)

// The environment label shows in the header chip (with its colour class) and in the page title.
func TestEnvLabelInChipAndTitle(t *testing.T) {
	get := func(label string) string {
		srv := newServerWith(t, web.Config{UIUser: "admision", UIPassword: "pass-de-pruebas", EnvLabel: label})
		resp, err := http.Get(srv.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	page := get("DEV")
	for _, want := range []string{`class="env-chip env-chip--dev"`, "Entorno DEV · datos sintéticos", " · Clínica Vitalia · DEV</title>"} {
		if !strings.Contains(page, want) {
			t.Errorf("page does not contain %q", want)
		}
	}
	page = get("")
	for _, want := range []string{`class="env-chip"`, "Entorno de pruebas · datos sintéticos", " · Clínica Vitalia</title>"} {
		if !strings.Contains(page, want) {
			t.Errorf("page without label does not contain %q", want)
		}
	}
}
