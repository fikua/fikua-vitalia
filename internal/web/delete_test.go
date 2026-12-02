package web_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fikua/fikua-vitalia/internal/adapterstub"
	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
	"github.com/fikua/fikua-vitalia/internal/web"
	"github.com/fikua/fikua-vitalia/internal/webhook"
)

type fakeDir struct {
	deleted []string
	err     error
}

func (d *fakeDir) EnsurePhysician(context.Context, directory.Physician) error { return nil }
func (d *fakeDir) DeletePhysician(_ context.Context, n string) error {
	d.deleted = append(d.deleted, n)
	return d.err
}

type deleteEnv struct {
	srv     *httptest.Server
	adapter *httptest.Server
	stub    *adapterstub.Stub
	dir     *fakeDir
	cookie  *http.Cookie
}

func newDeleteEnv(t *testing.T) *deleteEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := storetest.Open(t)
	stub := &adapterstub.Stub{PortalURL: "https://portal.test/"}
	adapterSrv := httptest.NewServer(stub.Handler())
	t.Cleanup(adapterSrv.Close)
	u, _ := url.Parse(adapterSrv.URL)
	client := cgcom.NewClient(u, &http.Client{Timeout: 5 * time.Second}, cgcom.StaticTokenSource("tok"), st)
	svc := enrollment.New(st, client, logger, false)
	dir := &fakeDir{}
	svc.Directory = dir
	receiver := &webhook.Receiver{Secret: secret, Tolerance: 5 * time.Minute, Sink: st, Logger: logger}
	ui, err := web.New(web.Config{UIUser: "admision", UIPassword: "pass-de-pruebas"}, st, svc, receiver, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ui.Handler())
	t.Cleanup(srv.Close)
	resp := login(t, srv, "pass-de-pruebas")
	return &deleteEnv{srv: srv, adapter: adapterSrv, stub: stub, dir: dir, cookie: resp.Cookies()[0]}
}

func (e *deleteEnv) do(t *testing.T, method, path string, form url.Values, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.AddCookie(e.cookie)
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// register enrols a physician through the UI and returns the path of their page.
func (e *deleteEnv) register(t *testing.T, coll string) string {
	t.Helper()
	resp, _ := e.do(t, http.MethodPost, "/gestion/profesionales", url.Values{
		"full_name": {"Laia Puig"}, "administrative_number": {"12345678Z"}, "collegiate_number": {coll}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("register: %d", resp.StatusCode)
	}
	return resp.Header.Get("Location")
}

func flashOf(t *testing.T, resp *http.Response) flashView {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == "vitalia_flash" && c.Value != "" {
			b, err := base64.RawURLEncoding.DecodeString(c.Value)
			if err != nil {
				t.Fatal(err)
			}
			var f flashView
			if err := json.Unmarshal(b, &f); err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
	t.Fatal("no flash")
	return flashView{}
}

type flashView struct {
	Kind   string `json:"k"`
	Text   string `json:"t"`
	Detail string `json:"d"`
}

func (e *deleteEnv) exists(t *testing.T, page string) bool {
	t.Helper()
	resp, _ := e.do(t, http.MethodGet, page, nil, nil)
	return resp.StatusCode == http.StatusOK
}

func TestDeleteNeedsAConfirmationStep(t *testing.T) {
	e := newDeleteEnv(t)
	page := e.register(t, "282812345")

	// The detail page offers the danger button; it only opens the confirmation.
	_, body := e.do(t, http.MethodGet, page, nil, nil)
	if !strings.Contains(body, `class="danger" type="submit">Eliminar médico</button>`) || !strings.Contains(body, `action="`+page+`/eliminar"`) {
		t.Fatal("the detail page has no danger button Eliminar médico")
	}
	resp, body := e.do(t, http.MethodGet, page+"/eliminar", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Sí, eliminar médico") || !strings.Contains(body, `method="post"`) {
		t.Fatalf("confirmation page: %d", resp.StatusCode)
	}
	if !e.exists(t, page) {
		t.Fatal("opening the confirmation deleted the physician")
	}

	// A POST from another site is refused, and deletes nothing.
	resp, _ = e.do(t, http.MethodPost, page+"/eliminar", url.Values{}, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if resp.StatusCode != http.StatusForbidden || !e.exists(t, page) {
		t.Fatalf("cross-site delete: %d", resp.StatusCode)
	}
	if resp, _ = e.do(t, http.MethodGet, "/gestion/profesionales/999/eliminar", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown physician: %d", resp.StatusCode)
	}
}

func TestDeleteCancelsAndRedirectsToTheList(t *testing.T) {
	e := newDeleteEnv(t)
	page := e.register(t, "282812345")

	resp, _ := e.do(t, http.MethodPost, page+"/eliminar", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/gestion/profesionales" {
		t.Fatalf("delete: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if f := flashOf(t, resp); f.Kind != "ok" || !strings.HasPrefix(f.Text, "Médico eliminado.") || !strings.Contains(f.Text, "cancelado") {
		t.Fatalf("flash = %+v", f)
	}
	if got := e.stub.Snapshot()[0].State; got != cgcom.Cancelled {
		t.Fatalf("adapter state = %s", got)
	}
	if e.exists(t, page) || len(e.dir.deleted) != 1 || e.dir.deleted[0] != "282812345" {
		t.Fatalf("still there, or directory deletes = %v", e.dir.deleted)
	}

	// Registering the same physician again works.
	again := e.register(t, "282812345")
	if again == page || !e.exists(t, again) {
		t.Fatalf("registered again at %s (was %s)", again, page)
	}
}

func TestDeleteWithdrawsACompletedEnrolment(t *testing.T) {
	e := newDeleteEnv(t)
	page := e.register(t, "282812340")
	id := e.stub.Snapshot()[0].ID
	if resp, _ := e.do(t, http.MethodPost, "/gestion/inscripciones/"+id+"/confirmar", url.Values{}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("confirm: %d", resp.StatusCode)
	}
	resp, _ := e.do(t, http.MethodPost, page+"/eliminar", url.Values{}, nil)
	if f := flashOf(t, resp); f.Kind != "ok" || !strings.Contains(f.Text, "retirado") {
		t.Fatalf("flash = %+v", f)
	}
	if got := e.stub.Snapshot()[0].State; got != cgcom.Withdrawn {
		t.Fatalf("adapter state = %s", got)
	}
}

func TestDeleteWithoutWithdrawalOffersLocalOnly(t *testing.T) {
	e := newDeleteEnv(t)
	e.stub.NoWithdrawal = true
	page := e.register(t, "282812340")
	id := e.stub.Snapshot()[0].ID
	e.do(t, http.MethodPost, "/gestion/inscripciones/"+id+"/confirmar", url.Values{}, nil)

	// The adapter cannot withdraw: a page says so, and nothing is deleted.
	resp, body := e.do(t, http.MethodPost, page+"/eliminar", url.Values{}, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "El adaptador CGCOM todavía no puede retirar una inscripción completada") ||
		!strings.Contains(body, "Eliminar solo en la clínica") || !strings.Contains(body, "conservará su inscripción en estado") {
		t.Fatalf("unsupported page: %d", resp.StatusCode)
	}
	if !e.exists(t, page) || len(e.dir.deleted) != 0 {
		t.Fatal("something was deleted")
	}

	// "Eliminar solo en la clínica" deletes locally; the adapter keeps COMPLETED.
	resp, _ = e.do(t, http.MethodPost, page+"/eliminar", url.Values{"solo_clinica": {"1"}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("local-only delete: %d", resp.StatusCode)
	}
	if f := flashOf(t, resp); f.Kind != "ok" || !strings.Contains(f.Text, "solo en la clínica") || !strings.Contains(f.Text, "conserva su inscripción") {
		t.Fatalf("flash = %+v", f)
	}
	if e.exists(t, page) || e.stub.Snapshot()[0].State != cgcom.Completed {
		t.Fatal("not deleted locally, or the adapter changed")
	}
}

func TestDeleteAdapterFailureAbortsWithTheReason(t *testing.T) {
	e := newDeleteEnv(t)
	page := e.register(t, "282812345")
	e.adapter.Close() // the adapter is down

	resp, _ := e.do(t, http.MethodPost, page+"/eliminar", url.Values{}, nil)
	f := flashOf(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != page || f.Kind != "error" ||
		f.Text != "No se ha eliminado al médico." || !strings.Contains(f.Detail, "call adapter") {
		t.Fatalf("%d %s %+v", resp.StatusCode, resp.Header.Get("Location"), f)
	}
	if !e.exists(t, page) || len(e.dir.deleted) != 0 {
		t.Fatal("something was deleted")
	}
}

func TestDeleteDirectoryFailureWarns(t *testing.T) {
	e := newDeleteEnv(t)
	e.dir.err = &directory.APIError{Method: "DELETE", Path: "/users/1", Status: 500, Body: "boom", System: "keycloak"}
	page := e.register(t, "282812345")

	resp, _ := e.do(t, http.MethodPost, page+"/eliminar", url.Values{}, nil)
	f := flashOf(t, resp)
	if resp.StatusCode != http.StatusSeeOther || f.Kind != "warn" || !strings.Contains(f.Text, "directorio de la clínica") || !strings.Contains(f.Detail, "keycloak") {
		t.Fatalf("%d %+v", resp.StatusCode, f)
	}
	if e.exists(t, page) {
		t.Fatal("the physician must be deleted anyway")
	}
}
