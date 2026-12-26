package web_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/doctorlogin"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
	"github.com/fikua/fikua-vitalia/internal/web"
	"github.com/fikua/fikua-vitalia/internal/webhook"
)

var (
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlTag     = regexp.MustCompile(`<[^>]*>`)
)

// readable is the text a person reads in a piece of HTML.
func readable(s string) string {
	s = htmlTag.ReplaceAllString(htmlComment.ReplaceAllString(s, ""), "")
	return strings.Join(strings.Fields(html.UnescapeString(s)), " ")
}

func TestExample8_SignInPageWarnsAgainstRealCredentialsBeforeTheButton(t *testing.T) {
	const notice = "Entorno de pruebas: no uses una credencial con datos reales"
	for _, label := range []string{"DEV", "STG"} {
		t.Run(label, func(t *testing.T) {
			logger := slog.New(slog.DiscardHandler)
			st := storetest.Open(t)
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			// The button is only there when the DoctorID sign-in is configured.
			signIn, err := doctorlogin.New(doctorlogin.Config{Issuer: "https://idp.test", ClientID: "vitalia",
				RedirectURL: "https://vitalia.test/profesional/callback", Scopes: []string{"openid", "doctorid"}, SigningKey: key})
			if err != nil {
				t.Fatal(err)
			}
			adapter := &url.URL{Scheme: "http", Host: "adapter.test"}
			svc := enrollment.New(st, cgcom.NewClient(adapter, &http.Client{}, cgcom.StaticTokenSource("t"), st), logger, false)
			ui, err := web.New(web.Config{UIUser: "rrhh", UIPassword: "x", EnvLabel: label}, st, svc,
				&webhook.Receiver{Secret: secret, Tolerance: time.Minute, Sink: st, Logger: logger}, signIn, logger)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(ui.Handler())
			t.Cleanup(srv.Close)

			resp, err := http.Get(srv.URL + "/profesional")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /profesional: %d %v", resp.StatusCode, err)
			}
			_, main, ok := strings.Cut(string(b), "<main")
			if !ok {
				t.Fatal("the page has no main content")
			}
			before, button, ok := strings.Cut(main, `<a class="button primary block doctorid-button"`)
			if !ok || !strings.Contains(readable("<a"+button), "Acceder con DoctorID") {
				t.Fatal("the page has no button to sign in with DoctorID")
			}
			if !strings.Contains(readable("<main"+before), notice) {
				t.Errorf("before the button the page does not say %q", notice)
			}
		})
	}
}
