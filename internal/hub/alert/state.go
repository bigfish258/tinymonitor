package alert

import "time"

type Condition uint8

const (
	ConditionUnknown Condition = iota
	ConditionHealthy
	ConditionFiring
)

type Action uint8

const (
	ActionNone Action = iota
	ActionTrigger
	ActionRecover
)

type State struct {
	Active    bool
	CoolUntil time.Time
}

func Advance(state State, condition Condition, observedAt time.Time, cooldown time.Duration) (State, Action) {
	switch condition {
	case ConditionFiring:
		if state.Active || observedAt.Before(state.CoolUntil) {
			return state, ActionNone
		}
		state.Active = true
		return state, ActionTrigger
	case ConditionHealthy:
		if !state.Active {
			return state, ActionNone
		}
		state.Active = false
		state.CoolUntil = observedAt.Add(cooldown)
		return state, ActionRecover
	default:
		return state, ActionNone
	}
}
