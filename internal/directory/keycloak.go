package directory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const mimeJSON = "application/json"

// Keycloak provisions physicians in Keycloak, with the same contract as
// Authentik. It uses the Admin REST API with the service account of a
// confidential client of the realm (client_credentials). The account needs
// the realm-management roles view-users, manage-users and query-groups.
type Keycloak struct {
	BaseURL      *url.URL // Keycloak base URL; the internal one in production, e.g. http://keycloak:8080
	Realm        string
	ClientID     string
	ClientSecret string // never logged, never in errors
	Group        string // group the physicians belong to
	HTTP         *http.Client

	mu      sync.Mutex
	groupID string
	token   string
	expires time.Time
}

// EnsurePhysician creates the physician's user, or brings it up to date:
// name, e-mail, attributes the clinic owns, enabled, and in the group. Other
// fields and attributes the user has are kept.
func (k *Keycloak) EnsurePhysician(ctx context.Context, p Physician) error {
	if p.CollegiateNumber == "" {
		return errors.New("directory: a physician needs a registration number")
	}
	groupID, err := k.group(ctx)
	if err != nil {
		return err
	}
	existing, err := k.findUser(ctx, p.CollegiateNumber)
	if err != nil {
		return err
	}

	attrs := map[string][]string{}
	user := map[string]any{}
	id := ""
	if existing != nil {
		for key, raw := range existing {
			user[key] = raw
		}
		_ = json.Unmarshal(existing["id"], &id)
		_ = json.Unmarshal(existing["attributes"], &attrs)
		if attrs == nil {
			attrs = map[string][]string{}
		}
	} else {
		user["username"] = p.CollegiateNumber
	}
	// Keycloak has first and last name; the whole name goes in firstName.
	user["firstName"] = strings.TrimSpace(p.FullName)
	user["enabled"] = true
	if p.Email != "" {
		user["email"] = p.Email
	}
	attrs["collegiate_number"] = []string{p.CollegiateNumber}
	attrs["administrative_number"] = []string{p.AdministrativeNumber}
	if p.Specialty != "" {
		attrs["specialty"] = []string{p.Specialty}
	}
	attrs["provisioned_by"] = []string{"vitalia"}
	user["attributes"] = attrs

	if existing == nil {
		loc, err := k.call(ctx, http.MethodPost, k.admin("/users"), user, nil)
		if err != nil {
			return err
		}
		if id = loc[strings.LastIndex(loc, "/")+1:]; id == "" {
			return errors.New("keycloak POST /users: no user id in the Location header")
		}
	} else if _, err := k.call(ctx, http.MethodPut, k.admin("/users/"+url.PathEscape(id)), user, nil); err != nil {
		return err
	}
	_, err = k.call(ctx, http.MethodPut, k.admin("/users/"+url.PathEscape(id)+"/groups/"+url.PathEscape(groupID)), nil, nil)
	return err
}

// DeletePhysician deletes the user whose username is the registration
// number. A user that does not exist is a success.
func (k *Keycloak) DeletePhysician(ctx context.Context, collegiateNumber string) error {
	if collegiateNumber == "" {
		return errors.New("directory: a physician needs a registration number")
	}
	existing, err := k.findUser(ctx, collegiateNumber)
	if err != nil || existing == nil {
		return err
	}
	var id string
	_ = json.Unmarshal(existing["id"], &id)
	if id == "" {
		return errors.New("keycloak: the user has no id")
	}
	_, err = k.call(ctx, http.MethodDelete, k.admin("/users/"+url.PathEscape(id)), nil, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil // deleted meanwhile
	}
	return err
}

// findUser returns the user representation with that username, or nil.
func (k *Keycloak) findUser(ctx context.Context, username string) (map[string]json.RawMessage, error) {
	var found []map[string]json.RawMessage
	q := url.Values{"username": {username}, "exact": {"true"}}.Encode()
	if _, err := k.call(ctx, http.MethodGet, k.admin("/users?"+q), nil, &found); err != nil {
		return nil, err
	}
	for _, r := range found {
		var name string
		_ = json.Unmarshal(r["username"], &name)
		if strings.EqualFold(name, username) {
			return r, nil
		}
	}
	return nil, nil
}

func (k *Keycloak) admin(path string) string {
	return "/admin/realms/" + url.PathEscape(k.Realm) + path
}

// group returns the physicians' group id, looked up once.
func (k *Keycloak) group(ctx context.Context) (string, error) {
	k.mu.Lock()
	id := k.groupID
	k.mu.Unlock()
	if id != "" {
		return id, nil
	}
	var found []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	q := url.Values{"search": {k.Group}, "exact": {"true"}}.Encode()
	if _, err := k.call(ctx, http.MethodGet, k.admin("/groups?"+q), nil, &found); err != nil {
		return "", err
	}
	for _, g := range found {
		if g.Name == k.Group {
			k.mu.Lock()
			k.groupID = g.ID
			k.mu.Unlock()
			return g.ID, nil
		}
	}
	return "", fmt.Errorf("directory: group %q not found in Keycloak", k.Group)
}

func (k *Keycloak) client() *http.Client {
	if k.HTTP != nil {
		return k.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// accessToken returns the cached token, or gets a new one with
// client_credentials. force drops the cache first (after a 401).
func (k *Keycloak) accessToken(ctx context.Context, force bool) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if force {
		k.token = ""
	}
	if k.token != "" && time.Now().Before(k.expires) {
		return k.token, nil
	}
	path := "/realms/" + url.PathEscape(k.Realm) + "/protocol/openid-connect/token"
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {k.ClientID}, "client_secret": {k.ClientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(k.BaseURL.String(), "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", mimeJSON)
	resp, err := k.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak POST %s: %w", path, unwrapURLError(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		// A token error body can echo request details: keep only the status.
		return "", &APIError{Method: http.MethodPost, Path: path, Status: resp.StatusCode, Body: "token request refused", System: "keycloak"}
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("keycloak POST %s: unreadable token response", path)
	}
	// Refresh shortly before the token expires.
	ttl := time.Duration(tok.ExpiresIn)*time.Second - 30*time.Second
	if ttl < 0 {
		ttl = 0 // too short to cache: the next call asks for a new one
	}
	k.token, k.expires = tok.AccessToken, time.Now().Add(ttl)
	return k.token, nil
}

// unwrapURLError drops the request URL from a transport error.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// call runs an admin request, retrying once with a fresh token on 401. It
// returns the Location header of the answer.
func (k *Keycloak) call(ctx context.Context, method, path string, in, out any) (string, error) {
	var payload []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return "", err
		}
		payload = b
	}
	short := strings.SplitN(path, "?", 2)[0]
	for attempt := 0; ; attempt++ {
		tok, err := k.accessToken(ctx, attempt > 0)
		if err != nil {
			return "", err
		}
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(k.BaseURL.String(), "/")+path, body)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", mimeJSON)
		if payload != nil {
			req.Header.Set("Content-Type", mimeJSON)
		}
		resp, err := k.client().Do(req)
		if err != nil {
			return "", fmt.Errorf("keycloak %s %s: %w", method, short, unwrapURLError(err))
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if resp.StatusCode/100 != 2 {
			cut := string(raw)
			if len(cut) > 300 {
				cut = cut[:300] + "…"
			}
			return "", &APIError{Method: method, Path: short, Status: resp.StatusCode, Body: cut, System: "keycloak"}
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return "", fmt.Errorf("keycloak %s %s: %w", method, short, err)
			}
		}
		return resp.Header.Get("Location"), nil
	}
}
