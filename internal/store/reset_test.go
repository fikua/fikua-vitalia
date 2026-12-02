package store_test

import (
	"context"
	"testing"

	"github.com/fikua/fikua-vitalia/internal/store"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
)

func TestResetAllDoctorIDBindings_ClearsEveryBindingAndIsIdempotent(t *testing.T) {
	st := storetest.Open(t)
	ctx := context.Background()
	var ids []int64
	for _, coll := range []string{"282812341", "282812342", "282812343"} {
		p, err := st.FindOrCreatePractitioner(ctx, store.Practitioner{FullName: "Laia Puig", AdministrativeNumber: "A" + coll, CollegiateNumber: coll})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	for _, id := range ids[:2] { // the third one never signed in
		if err := st.BindDoctorID(ctx, id, "https://old-idp", "sub"); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.ResetAllDoctorIDBindings(ctx)
	if err != nil || n != 2 {
		t.Fatalf("first reset = %d, %v; want 2", n, err)
	}
	for _, id := range ids {
		p, err := st.Practitioner(ctx, id)
		if err != nil || p.DoctorIDIssuer != "" || p.DoctorIDSubject != "" {
			t.Fatalf("practitioner %d still bound: %+v, %v", id, p, err)
		}
	}
	if n, err := st.ResetAllDoctorIDBindings(ctx); err != nil || n != 0 {
		t.Fatalf("second reset = %d, %v; want 0", n, err)
	}
}
