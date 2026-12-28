package desk

import "github.com/ns-consult/flyerbase/internal/problems"

// Epics: a problem's file may group its tasks under larger goals. The problem has
// them, not its tasks, so its owner can group what is on the desk already and change
// their mind, and nothing about a task or its tests changes with it.

// epicsOf reads the epics of a problem's document.
func epicsOf(m map[string]any) []problems.Epic {
	list, _ := m["epics"].([]any)
	var out []problems.Epic
	for _, x := range list {
		if e, ok := x.(map[string]any); ok {
			out = append(out, problems.Epic{Name: str(e, "name"), Title: str(e, "title"), Description: str(e, "description"), Tasks: strs(e, "tasks")})
		}
	}
	return out
}

// inEpics gives each task the epic that names it, or else the one of the item that it
// is a part of.
func inEpics(tasks []TaskStatus, epics []problems.Epic) {
	if len(epics) == 0 {
		return
	}
	of, partOf := map[string]string{}, map[string]string{}
	for _, e := range epics {
		for _, t := range e.Tasks {
			of[t] = e.Name
		}
	}
	for _, ts := range tasks {
		partOf[ts.Task] = ts.PartOf
	}
	for i := range tasks {
		// No item is its own part, but a loop here would hang the desk.
		for t, left := tasks[i].Task, len(tasks); t != "" && left >= 0; t, left = partOf[t], left-1 {
			if e := of[t]; e != "" {
				tasks[i].Epic = e
				break
			}
		}
	}
}
