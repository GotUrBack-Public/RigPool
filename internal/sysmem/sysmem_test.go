package sysmem

import "testing"

func TestAvailableMiBIsPlausible(t *testing.T) {
	got, err := AvailableMiB()
	if err != nil {
		t.Fatal(err)
	}
	if got < 64 || got > 64<<20 {
		t.Fatalf("implausible: %d MiB", got)
	}
}
