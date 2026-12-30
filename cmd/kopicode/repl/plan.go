package repl

import "strings"

// PlanControl is what /plan needs of the session (KOP-258).
type PlanControl struct {
	// On reports whether plan mode is on.
	On func() bool
	// Set turns it on or off.
	Set func(on bool)
}

// switchPlan handles /plan, /plan on and /plan off. Plan mode refuses file writes,
// shell and MCP calls, whatever the consent mode, and only this command, typed by
// the person, ends it.
func (l *Loop) switchPlan(arg string) {
	if l.plan.On == nil || l.plan.Set == nil {
		l.Notice("/plan is not available in this session")
		return
	}
	switch strings.TrimSpace(arg) {
	case "":
		state := "off"
		if l.plan.On() {
			state = "on"
		}
		l.Notice("plan mode: " + state + " (/plan on or /plan off to change)")
	case "on":
		l.plan.Set(true)
		l.Notice("plan mode: on. The model can read and search but not write, run shell or call MCP tools. /plan off ends it.")
	case "off":
		l.plan.Set(false)
		l.Notice("plan mode: off. Writes and shell are asked about again as usual.")
	default:
		l.Notice(`unknown argument "` + strings.TrimSpace(arg) + `": use /plan on or /plan off`)
	}
}
