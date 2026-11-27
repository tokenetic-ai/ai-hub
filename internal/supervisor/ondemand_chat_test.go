package supervisor

import (
	"encoding/json"
	"testing"
)

func TestStatsAddUpWaits(t *testing.T) {
	var a, b StatAgg
	a.addRec(StatRec{WaitMs: 2000})
	a.addRec(StatRec{})
	b.addRec(StatRec{WaitMs: 500, Outcome: OutcomeError})
	a.Merge(&b)
	if a.Waited != 2 || a.WaitMs != 2500 || a.Requests != 3 {
		t.Errorf("%+v", a)
	}
	js, _ := json.Marshal(a)
	var back StatAgg
	json.Unmarshal(js, &back)
	if back.Waited != 2 || back.WaitMs != 2500 {
		t.Errorf("stored as %s", js)
	}
}
