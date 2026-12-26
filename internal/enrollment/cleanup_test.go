package enrollment_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/log/logtest"

	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/store"
)

// slowDirectory is a Keycloak that holds the first delete until release.
type slowDirectory struct {
	mu       sync.Mutex
	users    map[string]bool
	once     sync.Once
	deleting chan struct{}
	release  chan struct{}
}

func newSlowDirectory() *slowDirectory {
	return &slowDirectory{users: map[string]bool{}, deleting: make(chan struct{}), release: make(chan struct{})}
}

func (d *slowDirectory) EnsurePhysician(_ context.Context, p directory.Physician) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.users[p.CollegiateNumber] = true
	return nil
}

func (d *slowDirectory) DeletePhysician(_ context.Context, n string) error {
	d.once.Do(func() { close(d.deleting) })
	<-d.release
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.users, n)
	return nil
}

// HR registers a physician again while the clean-up is deleting them: the
// registration must not be answered as done and then lost.
func TestCleanUp_RegistrationMeanwhileIsNotLost(t *testing.T) {
	e := newCleanupEnv(t)
	ctx := context.Background()
	e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	dir := newSlowDirectory()
	dir.users["282812341"] = true
	e.svc.Directory = dir
	e.svc.Now = func() time.Time { return time.Now().Add(91 * day) }

	cleaned, registered := make(chan struct{}), make(chan struct{})
	go func() { defer close(cleaned); e.svc.CleanUp(ctx) }()
	<-dir.deleting
	var again store.Practitioner
	go func() { defer close(registered); again = e.register(t, "Laia Puig Soler", "11111111H", "282812341") }()
	select {
	case <-registered:
		t.Error("the registration did not wait for the clean-up")
	case <-time.After(200 * time.Millisecond):
	}
	close(dir.release)
	<-cleaned
	<-registered

	e.wantKept(t, "registered during the clean-up", again, 1)
	if !dir.users["282812341"] {
		t.Error("the physician has no directory user")
	}
}

// HR registers a physician who already exists, and the adapter answers with
// the same enrolment: that is activity too.
func TestCleanUp_RepeatedRegistrationIsActivity(t *testing.T) {
	e := newCleanupEnv(t)
	p := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	between := time.Now()
	e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	e.cleanUpAt(between.Add(90 * day))
	e.wantKept(t, "registered again 90 days ago", p, 1)
	e.cleanUpAt(time.Now().Add(91 * day))
	e.wantDeleted(t, "no activity since then", p)
}

func TestCleanUp_AuditsEachDeletion(t *testing.T) {
	e := newCleanupEnv(t)
	p := e.register(t, "Laia Puig Soler", "11111111H", "282812341")
	rec := logtest.NewRecorder()
	prev := global.GetLoggerProvider()
	global.SetLoggerProvider(rec)
	t.Cleanup(func() { global.SetLoggerProvider(prev) })

	e.cleanUpAt(time.Now().Add(91 * day))

	e.wantDeleted(t, "expired physician", p)
	n := 0
	for _, records := range rec.Result() {
		for _, r := range records {
			if r.Body.AsString() != "practitioner.deleted" {
				continue
			}
			n++
			got := map[string]string{}
			for _, kv := range r.Attributes {
				got[string(kv.Key)] = kv.Value.String()
			}
			if got["outcome"] != "expired" {
				t.Errorf("audit event = %v, want outcome expired", got)
			}
		}
	}
	if n != 1 {
		t.Errorf("%d practitioner.deleted events, want 1", n)
	}
}

func TestRunCleanUp_RunsAtOnceAndAgainEveryInterval(t *testing.T) {
	e := newCleanupEnv(t)
	runs := make(chan struct{}, 100)
	e.svc.Now = func() time.Time { runs <- struct{}{}; return time.Now() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.svc.RunCleanUp(ctx, 10*time.Millisecond) }()
	for i := range 3 {
		select {
		case <-runs:
		case <-time.After(5 * time.Second):
			t.Fatalf("run %d did not happen", i+1)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunCleanUp did not stop")
	}
}
