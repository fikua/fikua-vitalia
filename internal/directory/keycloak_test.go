package directory_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fikua/fikua-vitalia/internal/directory"
)

// fakeKeycloak keeps users in memory, issues tokens and checks them.
type fakeKeycloak struct {
	mu          sync.Mutex
	users       map[string]map[string]any // by id
	members     map[string]bool           // "userID/groupID"
	next        int
	tokens      int // tokens issued
	groupSearch int
	groupName   string // group that exists; "" = none
	validToken  string // the only token the admin API accepts
	expiresIn   int
	writes      []string
}

func (f *fakeKeycloak) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/realms/fikua/protocol/openid-connect/token" {
			if r.Method != http.MethodPost || r.FormValue("grant_type") != "client_credentials" ||
				r.FormValue("client_id") != "vitalia-directory" || r.FormValue("client_secret") != "s3cret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.tokens++
			f.validToken = "tok-" + strconv.Itoa(f.tokens)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": f.validToken, "expires_in": f.expiresIn})
			return
		}
		if f.validToken == "" || r.Header.Get("Authorization") != "Bearer "+f.validToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		const base = "/admin/realms/fikua"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base+"/groups":
			f.groupSearch++
			res := []any{map[string]any{"id": "g-other", "name": "Vitalia Médicos extra"}}
			if r.URL.Query().Get("exact") == "true" && r.URL.Query().Get("search") == f.groupName {
				res = append(res, map[string]any{"id": "g-medicos", "name": f.groupName})
			}
			_ = json.NewEncoder(w).Encode(res)
		case r.Method == http.MethodGet && r.URL.Path == base+"/users":
			res := []any{}
			for _, u := range f.users {
				if u["username"] == r.URL.Query().Get("username") && r.URL.Query().Get("exact") == "true" {
					res = append(res, u)
				}
			}
			_ = json.NewEncoder(w).Encode(res)
		case r.Method == http.MethodPost && r.URL.Path == base+"/users":
			var u map[string]any
			_ = json.NewDecoder(r.Body).Decode(&u)
			f.next++
			id := "u-" + strconv.Itoa(f.next)
			u["id"] = id
			f.users[id] = u
			f.writes = append(f.writes, "create")
			w.Header().Set("Location", "http://kc.test"+base+"/users/"+id)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, base+"/users/") && strings.Contains(r.URL.Path, "/groups/"):
			rest := strings.TrimPrefix(r.URL.Path, base+"/users/")
			f.members[strings.Replace(rest, "/groups/", "/", 1)] = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, base+"/users/"):
			id := strings.TrimPrefix(r.URL.Path, base+"/users/")
			var u map[string]any
			_ = json.NewDecoder(r.Body).Decode(&u)
			f.users[id] = u
			f.writes = append(f.writes, "update")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, base+"/users/"):
			id := strings.TrimPrefix(r.URL.Path, base+"/users/")
			if _, ok := f.users[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(f.users, id)
			f.writes = append(f.writes, "delete")
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newKeycloak(t *testing.T) (*fakeKeycloak, *directory.Keycloak) {
	t.Helper()
	f := &fakeKeycloak{users: map[string]map[string]any{}, members: map[string]bool{}, groupName: "Vitalia Médicos", expiresIn: 300}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	return f, &directory.Keycloak{BaseURL: base, Realm: "fikua", ClientID: "vitalia-directory", ClientSecret: "s3cret", Group: "Vitalia Médicos"}
}

func TestKeycloakCreatesThenUpdatesKeepingOtherAttributes(t *testing.T) {
	f, k := newKeycloak(t)
	ctx := context.Background()
	p := directory.Physician{CollegiateNumber: "282812345", AdministrativeNumber: "12345678Z", FullName: "María García López",
		Email: "maria@example.test", Specialty: "Cardiología"}
	if err := k.EnsurePhysician(ctx, p); err != nil {
		t.Fatal(err)
	}
	u := f.users["u-1"]
	attrs := u["attributes"].(map[string]any)
	if u["username"] != "282812345" || u["firstName"] != "María García López" || u["email"] != "maria@example.test" || u["enabled"] != true ||
		attrs["collegiate_number"].([]any)[0] != "282812345" || attrs["administrative_number"].([]any)[0] != "12345678Z" ||
		attrs["specialty"].([]any)[0] != "Cardiología" || attrs["provisioned_by"].([]any)[0] != "vitalia" {
		t.Fatalf("created user = %v", u)
	}
	if !f.members["u-1/g-medicos"] {
		t.Fatalf("not in the group: %v", f.members)
	}

	// Someone added an attribute and a field in Keycloak; HR fixes the name.
	attrs["note"] = []any{"kept"}
	u["lastName"] = "kept too"
	p.FullName = "María García-López"
	if err := k.EnsurePhysician(ctx, p); err != nil {
		t.Fatal(err)
	}
	u = f.users["u-1"]
	attrs = u["attributes"].(map[string]any)
	if len(f.users) != 1 || u["id"] != "u-1" || u["firstName"] != "María García-López" || attrs["note"].([]any)[0] != "kept" ||
		u["lastName"] != "kept too" || attrs["collegiate_number"].([]any)[0] != "282812345" {
		t.Fatalf("updated user = %v", u)
	}
	if strings.Join(f.writes, ",") != "create,update" {
		t.Fatalf("writes = %v", f.writes)
	}
}

func TestKeycloakCachesGroupAndToken(t *testing.T) {
	f, k := newKeycloak(t)
	ctx := context.Background()
	for _, n := range []string{"1", "2", "3"} {
		if err := k.EnsurePhysician(ctx, directory.Physician{CollegiateNumber: n, AdministrativeNumber: "A" + n, FullName: "Médico " + n}); err != nil {
			t.Fatal(err)
		}
	}
	if f.groupSearch != 1 {
		t.Fatalf("group looked up %d times, want 1", f.groupSearch)
	}
	if f.tokens != 1 {
		t.Fatalf("%d tokens requested, want 1", f.tokens)
	}
}

func TestKeycloakRefreshesTheTokenOn401(t *testing.T) {
	f, k := newKeycloak(t)
	ctx := context.Background()
	p := directory.Physician{CollegiateNumber: "1", AdministrativeNumber: "A1", FullName: "Médico"}
	if err := k.EnsurePhysician(ctx, p); err != nil {
		t.Fatal(err)
	}
	// Keycloak revokes the token (restart, key rotation): the next call gets a 401, then a new token.
	f.mu.Lock()
	f.validToken = "revoked"
	f.mu.Unlock()
	p.CollegiateNumber = "2"
	if err := k.EnsurePhysician(ctx, p); err != nil {
		t.Fatal(err)
	}
	if f.tokens != 2 || len(f.users) != 2 {
		t.Fatalf("tokens = %d, users = %d", f.tokens, len(f.users))
	}
}

func TestKeycloakRenewsAnExpiringToken(t *testing.T) {
	f, k := newKeycloak(t)
	f.expiresIn = 10 // shorter than the 30 s safety margin: never reused
	ctx := context.Background()
	for _, n := range []string{"1", "2"} {
		if err := k.EnsurePhysician(ctx, directory.Physician{CollegiateNumber: n, AdministrativeNumber: "A", FullName: "M"}); err != nil {
			t.Fatal(err)
		}
	}
	if f.tokens < 2 {
		t.Fatalf("%d tokens, an expiring token must be renewed", f.tokens)
	}
}

func TestKeycloakMissingGroupAndAPIErrors(t *testing.T) {
	f, k := newKeycloak(t)
	ctx := context.Background()
	p := directory.Physician{CollegiateNumber: "1", AdministrativeNumber: "A1", FullName: "Médico"}

	// The group is matched by exact name: "Vitalia Médicos extra" does not count.
	f.groupName = ""
	if err := k.EnsurePhysician(ctx, p); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing group: %v", err)
	}
	if len(f.users) != 0 {
		t.Fatal("no user may be created without the group")
	}

	// A wrong client secret is an API error that never carries the secret.
	var apiErr *directory.APIError
	bad := &directory.Keycloak{BaseURL: k.BaseURL, Realm: "fikua", ClientID: "vitalia-directory", ClientSecret: "wrong-secret", Group: "Vitalia Médicos"}
	err := bad.EnsurePhysician(ctx, p)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("bad secret: %v", err)
	}

	// An unexpected answer of the admin API.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "expires_in": 60})
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	broken := &directory.Keycloak{BaseURL: base, Realm: "fikua", ClientID: "c", ClientSecret: "s", Group: "G"}
	err = broken.EnsurePhysician(ctx, p)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError || !strings.Contains(err.Error(), "keycloak") {
		t.Fatalf("admin error: %v", err)
	}
}

func TestKeycloakDeletePhysician(t *testing.T) {
	f, k := newKeycloak(t)
	ctx := context.Background()
	for _, n := range []string{"282812345", "282812346"} {
		if err := k.EnsurePhysician(ctx, directory.Physician{CollegiateNumber: n, AdministrativeNumber: "A" + n, FullName: "Médico"}); err != nil {
			t.Fatal(err)
		}
	}

	if err := k.DeletePhysician(ctx, "282812345"); err != nil {
		t.Fatal(err)
	}
	if len(f.users) != 1 || f.users["u-2"]["username"] != "282812346" {
		t.Fatalf("users after delete = %v", f.users)
	}
	// Not found is a success, and writes nothing.
	if err := k.DeletePhysician(ctx, "282812345"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if strings.Count(strings.Join(f.writes, ","), "delete") != 1 {
		t.Fatalf("writes = %v", f.writes)
	}
	if err := k.DeletePhysician(ctx, ""); err == nil {
		t.Fatal("an empty registration number must be refused")
	}
	// A wrong client secret is an API error.
	var apiErr *directory.APIError
	bad := &directory.Keycloak{BaseURL: k.BaseURL, Realm: "fikua", ClientID: "vitalia-directory", ClientSecret: "wrong", Group: "Vitalia Médicos"}
	if err := bad.DeletePhysician(ctx, "282812346"); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("bad secret: %v", err)
	}
}
