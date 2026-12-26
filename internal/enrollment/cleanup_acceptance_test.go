package enrollment_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/log/logtest"

	"github.com/fikua/fikua-vitalia/internal/adapterstub"
	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/store"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
	"github.com/fikua/fikua-vitalia/internal/webhook"
)

// Acceptance tests of the retention periods of personal data. The number in
// each name is the number of the approved example. The store writes with the
// real clock, so the tests age the data by moving Service.Now to the future.

const day = 24 * time.Hour

// keycloakUsers plays Keycloak: the users it has, by registration number.
type keycloakUsers struct {
	users   map[string]bool
	failFor string // deleting this user fails
}

func (k *keycloakUsers) EnsurePhysician(_ context.Context, p directory.Physician) error {
	k.users[p.CollegiateNumber] = true
	return nil
}

func (k *keycloakUsers) DeletePhysician(_ context.Context, n string) error {
	if n == k.failFor {
		// Keycloak's answer is quoted in the error, and it can name the user.
		return fmt.Errorf("keycloak DELETE: status 503: user %s (Rosa Fallida Mas, rosa.fallida@example.test, 22222222J) not available", n)
	}
	delete(k.users, n)
	return nil
}

type cleanupEnv struct {
	*env
	adapter  *calls
	keycloak *keycloakUsers
	logs     *bytes.Buffer // JSON lines, every level
}

func newCleanupEnv(t *testing.T) *cleanupEnv {
	t.Helper()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st := storetest.Open(t)
	stub := &adapterstub.Stub{Token: "tok", PortalURL: "https://portal.test/", WebhookSecret: secret}
	rec := &calls{}
	inner := stub.Handler()
	adapterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(adapterSrv.Close)
	u, err := url.Parse(adapterSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := cgcom.NewClient(u, &http.Client{Timeout: 5 * time.Second}, cgcom.StaticTokenSource("tok"), st)
	svc := enrollment.New(st, client, logger, false)
	keycloak := &keycloakUsers{users: map[string]bool{}}
	svc.Directory = keycloak
	platformSrv := httptest.NewServer(&webhook.Receiver{Secret: secret, Tolerance: 5 * time.Minute, Sink: st,
		Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(platformSrv.Close)
	stub.WebhookURL = platformSrv.URL
	return &cleanupEnv{env: &env{stub: stub, st: st, svc: svc}, adapter: rec, keycloak: keycloak, logs: logs}
}

// register is HR registering a physician.
func (e *cleanupEnv) register(t *testing.T, name, dni, coll string) store.Practitioner {
	t.Helper()
	p, err := e.svc.Enrol(context.Background(), enrollment.NewPractitioner{FullName: name, AdministrativeNumber: dni,
		CollegiateNumber: coll, Email: emailOf(name)})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func emailOf(name string) string {
	f := strings.Fields(strings.ToLower(name))
	return f[0] + "." + f[1] + "@example.test"
}

// cleanUpAt runs the daily clean-up as if it were now.
func (e *cleanupEnv) cleanUpAt(now time.Time) {
	e.svc.Now = func() time.Time { return now }
	e.svc.CleanUp(context.Background())
}

func (e *cleanupEnv) enrollmentIDs(t *testing.T, p store.Practitioner) []string {
	t.Helper()
	list, err := e.st.EnrollmentsOf(context.Background(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, enr := range list {
		ids = append(ids, enr.ID)
	}
	return ids
}

func (e *cleanupEnv) exists(t *testing.T, p store.Practitioner) bool {
	t.Helper()
	_, err := e.st.Practitioner(context.Background(), p.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func (e *cleanupEnv) wantDeleted(t *testing.T, who string, p store.Practitioner) {
	t.Helper()
	if e.exists(t, p) {
		t.Errorf("%s: still registered, want deleted", who)
	}
	if ids := e.enrollmentIDs(t, p); len(ids) != 0 {
		t.Errorf("%s: %d enrolments left, want 0", who, len(ids))
	}
}

func (e *cleanupEnv) wantKept(t *testing.T, who string, p store.Practitioner, enrolments int) {
	t.Helper()
	if !e.exists(t, p) {
		t.Errorf("%s: deleted, want kept", who)
	}
	if ids := e.enrollmentIDs(t, p); len(ids) != enrolments {
		t.Errorf("%s: %d enrolments, want %d", who, len(ids), enrolments)
	}
}

func (e *cleanupEnv) wantKeycloakUsers(t *testing.T, want ...string) {
	t.Helper()
	if got := slices.Sorted(maps.Keys(e.keycloak.users)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("Keycloak users = %v, want %v", got, want)
	}
}

func (e *cleanupEnv) login(t *testing.T, p store.Practitioner, outcome string, at time.Time, detail string) {
	t.Helper()
	if err := e.st.RecordLogin(context.Background(), store.LoginEvent{At: at, Outcome: outcome, PractitionerID: p.ID,
		CollegiateNumber: p.CollegiateNumber, Detail: detail}); err != nil {
		t.Fatal(err)
	}
}

// loginDetails returns the details of the stored accesses, sorted.
func (e *cleanupEnv) loginDetails(t *testing.T) []string {
	t.Helper()
	logins, err := e.st.RecentLogins(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range logins {
		out = append(out, l.Detail)
	}
	slices.Sort(out)
	return out
}

func TestExample1_DeniedAccessOf31DaysIsDeletedAndOf29DaysStays(t *testing.T) {
	e := newCleanupEnv(t)
	now := time.Now().UTC()
	e.login(t, store.Practitioner{}, store.LoginDenied, now.Add(-31*day), "31 days")
	e.login(t, store.Practitioner{}, store.LoginDenied, now.Add(-29*day), "29 days")

	e.cleanUpAt(now)

	if got := e.loginDetails(t); !slices.Equal(got, []string{"29 days"}) {
		t.Fatalf("denied accesses left = %q, want only the one of 29 days", got)
	}
}

// The other rows of the table of periods, with the pattern of example 1.
func TestExample1_Table_WebhooksAndAdapterCallsStay30Days(t *testing.T) {
	e := newCleanupEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, days := range []int{31, 29} {
		at, label := now.Add(-time.Duration(days)*day), fmt.Sprintf("%d days", days)
		if _, err := e.st.RecordWebhook(ctx, store.WebhookEvent{ReceivedAt: at, RawBody: label, Status: store.WebhookRejected}); err != nil {
			t.Fatal(err)
		}
		if err := e.st.RecordCall(ctx, cgcom.Call{At: at, Operation: label, Method: http.MethodGet, Path: "/x", Status: 200}); err != nil {
			t.Fatal(err)
		}
	}

	e.cleanUpAt(now)

	hooks, err := e.st.RecentWebhooks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || hooks[0].RawBody != "29 days" {
		t.Errorf("%d webhooks left, want only the one of 29 days", len(hooks))
	}
	made, err := e.st.RecentCalls(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 1 || made[0].Operation != "29 days" {
		t.Errorf("%d adapter calls left, want only the one of 29 days", len(made))
	}
}

func TestExample1_Table_GrantedAccessesStay90Days(t *testing.T) {
	e := newCleanupEnv(t)
	p := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	now := time.Now().UTC()
	e.login(t, p, store.LoginGranted, now.Add(-91*day), "91 days")
	e.login(t, p, store.LoginGranted, now.Add(-89*day), "89 days")
	e.login(t, p, store.LoginGranted, now.Add(-31*day), "31 days")

	e.cleanUpAt(now)

	if got := e.loginDetails(t); !slices.Equal(got, []string{"31 days", "89 days"}) {
		t.Fatalf("granted accesses left = %q, want those of 31 and 89 days", got)
	}
}

func TestExample2_PhysicianInactiveFor91DaysIsDeletedWithEverything(t *testing.T) {
	e := newCleanupEnv(t)
	ctx := context.Background()
	p := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	// Two enrolments: the first one cancelled, then enrolled again.
	if err := e.svc.Cancel(ctx, e.enrollmentIDs(t, p)[0]); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.EnrolAgain(ctx, p); err != nil {
		t.Fatal(err)
	}
	ids := e.enrollmentIDs(t, p)
	if len(ids) != 2 {
		t.Fatalf("setup: %d enrolments, want 2", len(ids))
	}
	now := time.Now().UTC().Add(91 * day)
	// Recent records that are not activity, still inside their own 30 days:
	// they go because the physician goes.
	recent := now.Add(-5 * day)
	e.login(t, p, store.LoginDenied, recent, "denied")
	for _, id := range ids {
		if _, err := e.st.RecordWebhook(ctx, store.WebhookEvent{EventID: "ev-" + id, ReceivedAt: recent, SignatureValid: true,
			Event: "other", EnrollmentID: id, RawBody: "{}", Status: store.WebhookIgnored}); err != nil {
			t.Fatal(err)
		}
		if err := e.st.RecordCall(ctx, cgcom.Call{At: recent, Operation: "getEnrollment", Method: http.MethodGet, Path: "/x",
			Status: 200, EnrollmentID: id}); err != nil {
			t.Fatal(err)
		}
	}
	e.wantKeycloakUsers(t, "282812341")

	e.cleanUpAt(now)

	e.wantDeleted(t, "inactive physician", p)
	e.wantKeycloakUsers(t)
	if got := e.loginDetails(t); len(got) != 0 {
		t.Errorf("%d accesses left, want 0", len(got))
	}
	if hooks, err := e.st.RecentWebhooks(ctx, 10); err != nil || len(hooks) != 0 {
		t.Errorf("%d webhooks left (%v), want 0", len(hooks), err)
	}
	if made, err := e.st.RecentCalls(ctx, 10); err != nil || len(made) != 0 {
		t.Errorf("%d adapter calls left (%v), want 0", len(made), err)
	}
}

func TestExample3_PhysicianRegisteredAYearAgoWhoEntered10DaysAgoIsKept(t *testing.T) {
	e := newCleanupEnv(t)
	active := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	inactive := e.register(t, "Pau Vidal Costa", "33333333P", "282812342")
	now := time.Now().UTC().Add(365 * day)
	e.login(t, active, store.LoginGranted, now.Add(-10*day), "10 days")

	e.cleanUpAt(now)

	e.wantKept(t, "physician who entered 10 days ago", active, 1)
	e.wantDeleted(t, "physician who never entered", inactive)
	e.wantKeycloakUsers(t, "282812341")
	if got := e.loginDetails(t); !slices.Equal(got, []string{"10 days"}) {
		t.Errorf("accesses left = %q, want the one of 10 days", got)
	}
}

func TestExample4_KeycloakUserIsKeptWhileAnotherPhysicianHasTheSameNumber(t *testing.T) {
	e := newCleanupEnv(t)
	const shared = "282812341"
	expired := e.register(t, "Laia Puig Soler", "11111111H", shared)
	active := e.register(t, "Pau Vidal Costa", "33333333P", shared)
	now := time.Now().UTC().Add(91 * day)
	e.login(t, active, store.LoginGranted, now.Add(-day), "granted")

	e.cleanUpAt(now)

	e.wantDeleted(t, "expired physician", expired)
	e.wantKept(t, "the other physician with the number", active, 1)
	e.wantKeycloakUsers(t, shared)

	// When the last one with the number expires, the user goes too.
	e.cleanUpAt(now.Add(91 * day))
	e.wantDeleted(t, "the other physician, once expired", active)
	e.wantKeycloakUsers(t)
}

func TestExample5_LateWebhookDoesNotCreateTheDeletedPhysicianAgain(t *testing.T) {
	e := newCleanupEnv(t)
	ctx := context.Background()
	p := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	id := e.enrollmentIDs(t, p)[0]
	now := time.Now().UTC().Add(91 * day)
	e.cleanUpAt(now)
	e.wantDeleted(t, "expired physician", p)
	// The ids of deleted enrolments have no period: a year later they still count.
	e.cleanUpAt(now.Add(365 * day))

	sent, err := e.stub.Act(ctx, id, "obtain")
	if err != nil || sent.Err != nil || sent.Status != http.StatusOK {
		t.Fatalf("webhook: %v %+v", err, sent)
	}
	e.svc.ProcessPending(ctx)

	hooks, err := e.st.WebhooksOf(ctx, id)
	if err != nil || len(hooks) != 1 || hooks[0].ProcessedAt.IsZero() {
		t.Fatalf("the late webhook was not received and processed: %d stored, %v", len(hooks), err)
	}
	rows, err := e.st.ListPractitioners(ctx)
	if err != nil || len(rows) != 0 {
		t.Errorf("%d physicians after the late webhook (%v), want 0", len(rows), err)
	}
	if _, err := e.st.Enrollment(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the enrolment came back: %v", err)
	}
}

func TestExample6_DeletedPhysicianCanBeRegisteredAgain(t *testing.T) {
	e := newCleanupEnv(t)
	old := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	oldID := e.enrollmentIDs(t, old)[0]
	e.cleanUpAt(time.Now().UTC().Add(91 * day))
	e.wantDeleted(t, "expired physician", old)
	e.wantKeycloakUsers(t)

	e.svc.Now = time.Now
	again := e.register(t, "Laia Puig Soler", "11111111H", "282812341")

	if again.ID == old.ID {
		t.Errorf("the new registration reuses the record %d", old.ID)
	}
	e.wantKept(t, "physician registered again", again, 1)
	e.wantKeycloakUsers(t, "282812341")
	// The adapter hands back the enrolment it kept, and it is live again.
	ids := e.enrollmentIDs(t, again)
	if len(ids) != 1 || ids[0] != oldID {
		t.Fatalf("enrolments = %v, want the one the adapter kept, %s", ids, oldID)
	}
	e.act(t, oldID, "obtain")
	if got := e.state(t, oldID); got.State != cgcom.PendingConfirmation {
		t.Errorf("state after the physician obtains the DoctorID = %s, want %s", got.State, cgcom.PendingConfirmation)
	}
	e.cleanUpAt(time.Now().UTC().Add(day))
	if !e.exists(t, again) {
		t.Error("the next clean-up deleted the new registration")
	}
}

func TestExample7_KeycloakFailureKeepsThatPhysicianAndIsRetriedTheNextDay(t *testing.T) {
	e := newCleanupEnv(t)
	// The failing one is in the middle: whatever the order, one comes after it.
	first := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	failing := e.register(t, "Rosa Fallida Mas", "22222222J", "282812342")
	last := e.register(t, "Pau Vidal Costa", "33333333P", "282812343")
	e.keycloak.failFor = "282812342"
	now := time.Now().UTC().Add(91 * day)
	e.logs.Reset()

	e.cleanUpAt(now)

	e.wantKept(t, "physician whose Keycloak user could not be deleted", failing, 1)
	e.wantDeleted(t, "first of the others", first)
	e.wantDeleted(t, "last of the others", last)
	e.wantKeycloakUsers(t, "282812342")
	if !hasProblemRecord(t, e.logs.String()) {
		t.Error("the Keycloak failure is not in the log (no WARN or ERROR record)")
	}
	wantNoPersonalData(t, e.logs.String(), first, failing, last)

	e.keycloak.failFor = ""
	e.cleanUpAt(now.Add(day))
	e.wantDeleted(t, "retried the next day", failing)
	e.wantKeycloakUsers(t)
}

func hasProblemRecord(t *testing.T, logs string) bool {
	t.Helper()
	for line := range strings.Lines(logs) {
		var r struct{ Level slog.Level }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		if r.Level >= slog.LevelWarn {
			return true
		}
	}
	return false
}

func wantNoPersonalData(t *testing.T, logs string, physicians ...store.Practitioner) {
	t.Helper()
	low := strings.ToLower(logs)
	for _, p := range physicians {
		for what, v := range map[string]string{"name": p.FullName, "DNI": p.AdministrativeNumber,
			"registration number": p.CollegiateNumber, "e-mail": p.Email} {
			if v == "" {
				t.Fatalf("setup: physician %d has no %s", p.ID, what)
			}
			if strings.Contains(low, strings.ToLower(v)) {
				t.Errorf("the log has the %s of a physician (%s)", what, v)
			}
		}
	}
}

// Activity is the registration, a granted access or a change in the
// enrolment: each one alone keeps the physician.
func TestNever_DeletesAPhysicianWithRecentActivity(t *testing.T) {
	e := newCleanupEnv(t)
	inactive := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	entered := e.register(t, "Pau Vidal Costa", "33333333P", "282812342")
	changed := e.register(t, "Rosa Marti Mas", "22222222J", "282812343")
	// limit is the moment that is exactly 90 days old in the clean-up: what is
	// written before it has expired and what is written after it has not.
	time.Sleep(50 * time.Millisecond)
	limit := time.Now().UTC()
	time.Sleep(50 * time.Millisecond)
	registered := e.register(t, "Nil Sanz Roca", "44444444A", "282812344")
	e.act(t, e.enrollmentIDs(t, changed)[0], "obtain")
	e.login(t, entered, store.LoginGranted, limit.Add(day), "89 days")

	e.cleanUpAt(limit.Add(90 * day))

	e.wantKept(t, "registered less than 90 days ago", registered, 1)
	e.wantKept(t, "entered 89 days ago", entered, 1)
	e.wantKept(t, "enrolment changed less than 90 days ago", changed, 1)
	e.wantDeleted(t, "no activity for more than 90 days", inactive)
	e.wantKeycloakUsers(t, "282812342", "282812343", "282812344")
}

func TestNever_WritesPersonalDataInTheLogs(t *testing.T) {
	e := newCleanupEnv(t)
	deleted := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	failing := e.register(t, "Rosa Fallida Mas", "22222222J", "282812342")
	kept := e.register(t, "Pau Vidal Costa", "33333333P", "282812343")
	e.keycloak.failFor = "282812342"
	now := time.Now().UTC().Add(91 * day)
	e.login(t, kept, store.LoginGranted, now.Add(-day), "granted")

	// The audit events and the default logger are logs too.
	auditLog := logtest.NewRecorder()
	prevProvider, prevDefault := global.GetLoggerProvider(), slog.Default()
	global.SetLoggerProvider(auditLog)
	slog.SetDefault(slog.New(slog.NewJSONHandler(e.logs, nil)))
	t.Cleanup(func() {
		global.SetLoggerProvider(prevProvider)
		slog.SetDefault(prevDefault)
	})
	e.logs.Reset()

	e.cleanUpAt(now)

	e.wantDeleted(t, "expired physician", deleted)
	all := e.logs.String()
	if all == "" {
		t.Error("the clean-up logged nothing, not even the Keycloak failure")
	}
	for _, records := range auditLog.Result() {
		for _, r := range records {
			all += fmt.Sprintln(r.Body.String())
			for _, kv := range r.Attributes {
				all += fmt.Sprintln(kv.Key, kv.Value.String())
			}
		}
	}
	wantNoPersonalData(t, all, deleted, failing, kept)
}

func TestNever_ChangesAnythingInEUDIStack(t *testing.T) {
	e := newCleanupEnv(t)
	ctx := context.Background()
	open := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	completed := e.register(t, "Pau Vidal Costa", "33333333P", "282812340") // ends in 0: already has a DoctorID
	openID, completedID := e.enrollmentIDs(t, open)[0], e.enrollmentIDs(t, completed)[0]
	if err := e.svc.Decide(ctx, completedID, cgcom.Confirm); err != nil {
		t.Fatal(err)
	}
	before := e.adapter.count("")

	e.cleanUpAt(time.Now().UTC().Add(91 * day))

	e.wantDeleted(t, "physician with an open enrolment", open)
	e.wantDeleted(t, "physician with a completed enrolment", completed)
	if n := e.adapter.count("") - before; n != 0 {
		t.Errorf("the clean-up called the EUDIStack adapter %d times, want 0", n)
	}
	if got := e.stubState(t, openID); got != cgcom.Initiated {
		t.Errorf("open enrolment at the adapter = %s, want %s", got, cgcom.Initiated)
	}
	if got := e.stubState(t, completedID); got != cgcom.Completed {
		t.Errorf("completed enrolment at the adapter = %s, want %s", got, cgcom.Completed)
	}
}
