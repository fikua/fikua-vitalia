package web_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/doctorlogin"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/idpstub"
	"github.com/fikua/fikua-vitalia/internal/store"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
	"github.com/fikua/fikua-vitalia/internal/web"
)

// blockingDir holds the delete of the directory user until release.
type blockingDir struct{ deleting, release chan struct{} }

func (d blockingDir) EnsurePhysician(context.Context, directory.Physician) error { return nil }
func (d blockingDir) DeletePhysician(context.Context, string) error {
	close(d.deleting)
	<-d.release
	return nil
}

// A physician signs in while the clean-up is deleting them. Granting the
// access and deleting the physician must not both happen.
func TestSignInDuringTheCleanUpIsNotGrantedToADeletedPhysician(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.DiscardHandler)
	st := storetest.Open(t)
	clinic := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(clinic.Close)
	idpSrv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(idpSrv.Close)
	idp := &idpstub.IdP{Issuer: idpSrv.URL, Holders: func() []idpstub.Holder {
		return []idpstub.Holder{{CollegiateNumber: "282810001", GivenName: "LAIA", FamilyName: "PUIG SOLER"}}
	}, Client: idpstub.Client{ID: "vitalia", RedirectURI: clinic.URL + "/profesional/callback", JWKSURL: clinic.URL + "/.well-known/jwks.json"}}
	idpSrv.Config.Handler = idp.Handler()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	login, err := doctorlogin.New(doctorlogin.Config{Issuer: idpSrv.URL, ClientID: "vitalia",
		RedirectURL: clinic.URL + "/profesional/callback", Scopes: []string{"openid", "doctorid"}, SigningKey: key})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("http://adapter.invalid")
	svc := enrollment.New(st, cgcom.NewClient(u, &http.Client{}, cgcom.StaticTokenSource("t"), st), logger, false)
	dir := blockingDir{deleting: make(chan struct{}), release: make(chan struct{})}
	svc.Directory = dir
	svc.Now = func() time.Time { return time.Now().Add(91 * 24 * time.Hour) }
	ui, err := web.New(web.Config{UIUser: "rrhh", UIPassword: "x"}, st, svc, http.NotFoundHandler(), login, logger)
	if err != nil {
		t.Fatal(err)
	}
	clinic.Config.Handler = ui.Handler()
	p, err := st.FindOrCreatePractitioner(ctx, store.Practitioner{FullName: "Laia Puig Soler", AdministrativeNumber: "11111111H", CollegiateNumber: "282810001"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertEnrollment(ctx, p.ID, cgcom.Enrollment{ID: "e1", State: cgcom.Completed, CollegiateNumber: "282810001"}, []byte(`{}`), true); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	resp, err := browser.Get(clinic.URL + "/profesional/entrar")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`name="req" value="([^"]+)"`).FindSubmatch(page)
	if m == nil {
		t.Fatalf("no sign-in form: %s", page)
	}

	cleaned, signedIn := make(chan struct{}), make(chan error, 1)
	go func() { defer close(cleaned); svc.CleanUp(ctx) }()
	<-dir.deleting
	go func() {
		resp, err := browser.PostForm(idpSrv.URL+"/authorize", url.Values{"req": {string(m[1])}, "doctorid": {"282810001"}})
		if err == nil {
			resp.Body.Close()
		}
		signedIn <- err
	}()
	time.Sleep(300 * time.Millisecond) // the sign-in reaches the access rule
	close(dir.release)
	<-cleaned
	if err := <-signedIn; err != nil {
		t.Fatal(err)
	}

	if _, err := st.Practitioner(ctx, p.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("practitioner: %v, want deleted", err)
	}
	logins, err := st.RecentLogins(ctx, 10)
	if err != nil || len(logins) != 1 {
		t.Fatalf("logins = %+v, %v", logins, err)
	}
	if l := logins[0]; l.Outcome != store.LoginDenied || l.Reason != doctorlogin.ReasonNotRegistered || l.PractitionerID != 0 {
		t.Errorf("sign-in = %s %s for physician %d; want denied, not registered", l.Outcome, l.Reason, l.PractitionerID)
	}
}
