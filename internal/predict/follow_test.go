package predict

import (
	"fmt"
	"testing"
)

func TestListFollowsLearnsListToDetail(t *testing.T) {
	m := NewModel()
	for i := 0; i < 4; i++ {
		res := fmt.Sprintf(`{"results":[{"id":"r%d-1","title":"a"},{"id":"r%d-2","title":"b"},{"id":"r%d-3","title":"c"}]}`, i, i, i)
		m.ObserveRun([]Call{
			NewCall("search", []byte(`{"query":"q"}`), []byte(res)),
			NewCall("fetch", []byte(fmt.Sprintf(`{"id":"r%d-1"}`, i)), []byte(`{"text":"one"}`)),
			NewCall("fetch", []byte(fmt.Sprintf(`{"id":"r%d-2"}`, i)), []byte(`{"text":"two"}`)),
			// Two arguments: never a list-following target.
			NewCall("lookup", []byte(fmt.Sprintf(`{"id":"r%d-1","lang":"en"}`, i)), []byte(`{}`)),
		})
	}
	all := func(string) bool { return true }
	lfs := m.ListFollows(3, 0.6, all)
	if len(lfs) != 1 {
		t.Fatalf("got %d links: %+v", len(lfs), lfs)
	}
	lf := lfs[0]
	if lf.Tool != "fetch" || lf.Arg != "id" || lf.SrcTool != "search" || lf.Pattern != "results[*].id" || lf.Prec < 0.6 {
		t.Fatalf("link %+v", lf)
	}
	if got := m.ListFollows(3, 0.6, func(tool string) bool { return tool != "fetch" }); len(got) != 0 {
		t.Fatalf("an ineligible tool was followed: %+v", got)
	}
	if got := m.ListFollows(100, 0.6, all); len(got) != 0 {
		t.Fatalf("followed without enough evidence: %+v", got)
	}
}

func TestResultValuesKeepsOrderAndDropsRepeats(t *testing.T) {
	c := NewCall("search", []byte(`{"query":"x"}`), []byte(`{"results":[{"id":"b"},{"id":"a"},{"id":"b"},{"id":7}]}`))
	got := c.ResultValues("results[*].id")
	want := []string{`"b"`, `"a"`, `7`}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
