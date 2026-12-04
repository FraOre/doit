package controller

import "github.com/FraOre/doit/internal/state"

// reviewAdmissionAvailable preserves a prospective review for earlier tasks
// in acceptance order, including their currently ineligible dependents.
// These are scheduling claims and are released when work can no longer
// reach review. An earlier task retains priority if a correction uses more
// review turns than were known when later work was admitted.
func (p *planExecution) reviewAdmissionAvailable(snap state.Snapshot, taskID string) bool {
	current := taskSnapshot(&snap, taskID)
	if current != nil && current.State != state.TaskPending {
		return true
	}
	remaining := p.limits.ReviewerInvocations - snap.Reservations.ReviewerInvocations
	blocked := make(map[string]bool, len(p.order))
	for _, id := range p.order {
		if id == taskID {
			break
		}
		task := taskSnapshot(&snap, id)
		blocked[id] = task.State == state.TaskBlocked
		for _, dep := range p.tasks[id].task.DependsOn {
			blocked[id] = blocked[id] || blocked[dep]
		}
		if blocked[id] || task.State == state.TaskApproved {
			continue
		}
		remaining--
	}
	return remaining > 0
}
