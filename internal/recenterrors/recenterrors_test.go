package recenterrors

import "testing"

func TestRingKeepsTheNewestFirst(t *testing.T) {
	r := New(2)
	r.Add("first")
	r.Add("second")
	r.Add("third")
	got := r.Snapshot()
	if len(got) != 2 || got[0].Message != "third" || got[1].Message != "second" {
		t.Fatalf("snapshot = %+v", got)
	}
	if got[0].At.IsZero() || got[0].At.Location().String() != "UTC" {
		t.Fatalf("entry time = %v", got[0].At)
	}
	got[0].Message = "changed"
	if r.Snapshot()[0].Message != "third" {
		t.Fatal("snapshot shares the ring's storage")
	}
}

func TestNilRing(t *testing.T) {
	var r *Ring
	r.Add("ignored")
	if got := r.Snapshot(); got == nil || len(got) != 0 {
		t.Fatalf("nil snapshot = %#v", got)
	}
}
