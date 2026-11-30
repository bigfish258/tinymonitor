package alert

import (
	"testing"
	"time"
)

func TestAdvanceTriggersOnceRecoversOnceAndHonorsCooldown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	state, action := Advance(State{}, ConditionFiring, now, time.Hour)
	if action != ActionTrigger || !state.Active {
		t.Fatalf("first firing = %#v, %v", state, action)
	}
	state, action = Advance(state, ConditionFiring, now.Add(time.Minute), time.Hour)
	if action != ActionNone || !state.Active {
		t.Fatalf("continued firing = %#v, %v", state, action)
	}
	state, action = Advance(state, ConditionUnknown, now.Add(2*time.Minute), time.Hour)
	if action != ActionNone || !state.Active {
		t.Fatalf("unknown evidence must not recover = %#v, %v", state, action)
	}
	state, action = Advance(state, ConditionHealthy, now.Add(3*time.Minute), time.Hour)
	if action != ActionRecover || state.Active || !state.CoolUntil.Equal(now.Add(63*time.Minute)) {
		t.Fatalf("recovery = %#v, %v", state, action)
	}
	state, action = Advance(state, ConditionFiring, now.Add(10*time.Minute), time.Hour)
	if action != ActionNone || state.Active {
		t.Fatalf("cooldown firing = %#v, %v", state, action)
	}
	state, action = Advance(state, ConditionFiring, now.Add(64*time.Minute), time.Hour)
	if action != ActionTrigger || !state.Active {
		t.Fatalf("post-cooldown firing = %#v, %v", state, action)
	}
}
