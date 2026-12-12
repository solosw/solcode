package agent

import "path/filepath"

// DrainNotifications consumes this parent session's detached-run completions.
// Other sessions and projects retain their own mailbox entries. Notifications
// are process-local; durable results remain accessible through status/history.
func (c *Coordinator) DrainNotifications(scope Scope) []Event {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var events []Event
	remaining := c.notifications[:0]
	for _, event := range c.notifications {
		status := event.Status
		if status.ParentSessionID == scope.ParentSessionID && filepath.Clean(status.ProjectWorkDir()) == filepath.Clean(scope.WorkDir) && (scope.ParentSessionID != "" || status.ParentID == scope.ParentID) {
			events = append(events, event)
		} else {
			remaining = append(remaining, event)
		}
	}
	clear(c.notifications[len(remaining):])
	c.notifications = remaining
	return events
}

// Close cancels and joins owned runs before their shared tools are closed.
func (c *Coordinator) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	type run struct {
		cancel func()
		done   <-chan struct{}
	}
	var running []run
	for _, a := range c.agents {
		if active(a) {
			running = append(running, run{a.cancel, a.done})
		}
	}
	c.mu.Unlock()
	if c.messageCancel != nil {
		c.messageCancel()
	}
	for _, a := range running {
		a.cancel()
	}
	for _, a := range running {
		<-a.done
	}
	c.messageWG.Wait()
}
