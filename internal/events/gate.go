package events

import (
	"maps"
	"sync/atomic"
)

// Gate holds what a super-admin chose to log. It keeps nothing until Set is called, so that events are
// not stored before the setting is known.
type Gate struct{ state atomic.Pointer[gateState] }

type gateState struct {
	on     bool
	levels Levels
}

// Set replaces the choice.
func (g *Gate) Set(on bool, levels Levels) {
	g.state.Store(&gateState{on: on, levels: maps.Clone(levels)})
}

// On reports whether anything is logged at all.
func (g *Gate) On() bool {
	st := g.state.Load()
	return st != nil && st.on
}

// Known reports whether Set has been called.
func (g *Gate) Known() bool { return g.state.Load() != nil }

// Allow reports whether an event is kept. It fits Options.Allow.
func (g *Gate) Allow(area Area, sev Severity) bool {
	st := g.state.Load()
	return st != nil && st.on && st.levels.Allows(area, sev)
}

// Levels returns the level of every area.
func (g *Gate) Levels() Levels {
	st := g.state.Load()
	out := make(Levels, len(Areas))
	for _, area := range Areas {
		out[area] = LevelAll
		if st != nil && ValidLevel(st.levels[area]) {
			out[area] = st.levels[area]
		}
	}
	return out
}
