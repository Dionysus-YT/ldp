package execution

import "testing"

func Test过期不改写终态也不触发重派(t *testing.T) {
	for _, state := range []string{"STARTING", "RUNNING", "CANCELLING"} {
		d, changed := DecideExpiry(state)
		if !changed || d.Terminal() || d.State != state || !d.RequiresReview {
			t.Fatal(state)
		}
	}
	for _, state := range []string{"SUCCEEDED", "FAILED", "CANCELLED", "WAITING_SCHEDULE", ""} {
		if d, changed := DecideExpiry(state); changed || d.State != state {
			t.Fatal(state)
		}
	}
}
func Test预算准入边界(t *testing.T) {
	b := BudgetFacts{Active: 1, Capacity: 2, Total: 100, Held: 60, Available: 40}
	if !b.Admits(40) || b.Admits(41) || b.Admits(0) {
		t.Fatal("预算临界值")
	}
	for _, bad := range []BudgetFacts{{1, 1, 0, 100, 0, 100}, {0, 1, 1, 100, 0, 100}, {0, 1, 0, 100, 101, 100}, {0, 1, 0, 100, 0, 39}} {
		if bad.Admits(40) {
			t.Fatal(bad)
		}
	}
}
