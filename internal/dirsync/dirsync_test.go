package dirsync_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/dirsync"
	"github.com/fikua/fikua-vitalia/internal/store"
)

type fakeSource struct {
	rows     []store.PractitionerRow
	resets   int
	resetN   int64
	listErr  error
	resetErr error
}

func (f *fakeSource) ListPractitioners(context.Context) ([]store.PractitionerRow, error) {
	return f.rows, f.listErr
}

func (f *fakeSource) ResetAllDoctorIDBindings(context.Context) (int64, error) {
	f.resets++
	return f.resetN, f.resetErr
}

type fakeDir struct {
	calls  []directory.Physician
	failOn map[string]error // by registration number
}

func (f *fakeDir) EnsurePhysician(_ context.Context, p directory.Physician) error {
	f.calls = append(f.calls, p)
	return f.failOn[p.CollegiateNumber]
}

func row(id int64, coll, iss, sub string) store.PractitionerRow {
	return store.PractitionerRow{Practitioner: store.Practitioner{ID: id, FullName: "Laia Puig " + coll,
		AdministrativeNumber: "ADMIN" + coll, CollegiateNumber: coll, Specialty: "Cardiología", Email: coll + "@vitalia.test",
		DoctorIDIssuer: iss, DoctorIDSubject: sub}}
}

func logTo(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestRun(t *testing.T) {
	rows := []store.PractitionerRow{row(1, "2828001", "https://old", "s1"), row(2, "2828002", "", ""), row(3, "2828003", "https://old", "s3")}
	boom := errors.New("boom")
	tests := []struct {
		name       string
		opts       dirsync.Options
		failOn     map[string]error
		resetN     int64
		resetErr   error
		want       dirsync.Result
		wantCalls  int
		wantResets int
		wantErr    error
	}{
		{name: "all synced", want: dirsync.Result{Total: 3, Synced: 3}, wantCalls: 3},
		{name: "continues after a failure", failOn: map[string]error{"2828002": boom},
			want: dirsync.Result{Total: 3, Synced: 2, Failed: 1}, wantCalls: 3, wantErr: dirsync.ErrFailures},
		{name: "reset after the sync", opts: dirsync.Options{ResetBindings: true}, resetN: 2,
			want: dirsync.Result{Total: 3, Synced: 3, BindingsReset: 2}, wantCalls: 3, wantResets: 1},
		{name: "reset without bindings is a no-op", opts: dirsync.Options{ResetBindings: true},
			want: dirsync.Result{Total: 3, Synced: 3}, wantCalls: 3, wantResets: 1},
		{name: "reset error", opts: dirsync.Options{ResetBindings: true}, resetErr: boom,
			want: dirsync.Result{Total: 3, Synced: 3}, wantCalls: 3, wantResets: 1, wantErr: boom},
		{name: "dry run changes nothing", opts: dirsync.Options{DryRun: true},
			want: dirsync.Result{Total: 3, Synced: 3}},
		{name: "dry run with reset counts the bindings", opts: dirsync.Options{DryRun: true, ResetBindings: true},
			want: dirsync.Result{Total: 3, Synced: 3, BindingsReset: 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeSource{rows: rows, resetN: tt.resetN, resetErr: tt.resetErr}
			dir := &fakeDir{failOn: tt.failOn}
			var buf bytes.Buffer
			got, err := dirsync.Run(context.Background(), src, dir, tt.opts, logTo(&buf))
			if tt.wantErr == nil && err != nil || tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("result = %+v, want %+v", got, tt.want)
			}
			if len(dir.calls) != tt.wantCalls {
				t.Fatalf("%d directory calls, want %d", len(dir.calls), tt.wantCalls)
			}
			if src.resets != tt.wantResets {
				t.Fatalf("%d resets, want %d", src.resets, tt.wantResets)
			}
		})
	}
}

func TestRun_PassesTheRegistrationFields(t *testing.T) {
	src := &fakeSource{rows: []store.PractitionerRow{row(7, "2828007", "", "")}}
	dir := &fakeDir{}
	if _, err := dirsync.Run(context.Background(), src, dir, dirsync.Options{}, logTo(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	want := directory.Physician{CollegiateNumber: "2828007", AdministrativeNumber: "ADMIN2828007", FullName: "Laia Puig 2828007",
		Email: "2828007@vitalia.test", Specialty: "Cardiología"}
	if len(dir.calls) != 1 || dir.calls[0] != want {
		t.Fatalf("calls = %+v, want [%+v]", dir.calls, want)
	}
}

func TestRun_LogsIdAndOutcomeButNoPersonalData(t *testing.T) {
	src := &fakeSource{rows: []store.PractitionerRow{row(1, "2828001", "", ""), row(2, "2828002", "", "")}}
	dir := &fakeDir{failOn: map[string]error{"2828002": errors.New("boom")}}
	var buf bytes.Buffer
	_, _ = dirsync.Run(context.Background(), src, dir, dirsync.Options{}, logTo(&buf))
	out := buf.String()
	for _, want := range []string{`"physician synced" practitioner_id=1`, `"physician sync failed" practitioner_id=2`, `"directory sync finished"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"Laia", "ADMIN", "vitalia.test"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaks %q:\n%s", secret, out)
		}
	}
}

func TestRun_ListError(t *testing.T) {
	boom := errors.New("db down")
	_, err := dirsync.Run(context.Background(), &fakeSource{listErr: boom}, &fakeDir{}, dirsync.Options{}, logTo(&bytes.Buffer{}))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_StopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := &fakeDir{}
	_, err := dirsync.Run(ctx, &fakeSource{rows: []store.PractitionerRow{row(1, "2828001", "", "")}}, dir, dirsync.Options{}, logTo(&bytes.Buffer{}))
	if !errors.Is(err, context.Canceled) || len(dir.calls) != 0 {
		t.Fatalf("err = %v, calls = %d", err, len(dir.calls))
	}
}
