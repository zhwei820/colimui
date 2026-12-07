package app

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
)

// composeActionKey marks a project-wide action in activeActions; the prefix
// cannot collide with a docker container ID.
func composeActionKey(project string) string {
	return "compose:" + project
}

// composeIDs ignores the search and running-only filters: a project action
// must reach every container of the project, not just the visible rows.
func (m model) composeIDs(project string, runningOnly bool) []string {
	var ids []string
	for _, c := range m.containers {
		if c.ComposeProject != project {
			continue
		}
		if runningOnly && !isRunning(c.State) {
			continue
		}
		ids = append(ids, c.ID)
	}
	return ids
}

func (m model) composeBusy(project string) bool {
	_, busy := m.activeContainerAction(composeActionKey(project))
	return busy
}

func (m model) stopSelectedGroup() (tea.Model, tea.Cmd) {
	project := m.selectedGroupName()
	if project == "" {
		return m, nil
	}
	if m.composeBusy(project) {
		return m, nil
	}
	ids := m.composeIDs(project, true)
	if len(ids) == 0 {
		m.status = "no running containers in " + project
		return m, nil
	}
	m.status = fmt.Sprintf("stopping %d containers in %s", len(ids), project)
	steps := [][]string{append([]string{"stop"}, ids...)}
	return m, tea.Batch(m.composeActionCmd(project, "stop all", steps), spinnerTick())
}

func (m model) confirmGroupDelete() (tea.Model, tea.Cmd) {
	project := m.selectedGroupName()
	if project == "" || m.composeBusy(project) {
		return m, nil
	}
	m.confirmDelete = true
	m.deleteProfile, m.deleteID, m.deleteGroup = m.currentProfileName(), "", project
	m.deleteChoice = 0
	m.status = "delete all containers in " + project + "? y/n"
	return m, nil
}

// dispatchGroupDelete re-reads the project at confirm time so containers that
// appeared while the dialog was open are removed too. Running containers are
// stopped first so they get a graceful SIGTERM instead of rm -f's SIGKILL.
func (m model) dispatchGroupDelete() (tea.Model, tea.Cmd) {
	project := m.deleteGroup
	ids := m.composeIDs(project, false)
	if m.deleteProfile != m.currentProfileName() || len(ids) == 0 {
		m.cancelDeleteConfirmation("delete canceled: project changed")
		return m, nil
	}
	m.confirmDelete = false
	m.deleteProfile, m.deleteGroup, m.deleteChoice = "", "", 0
	var steps [][]string
	if running := m.composeIDs(project, true); len(running) > 0 {
		steps = append(steps, append([]string{"stop"}, running...))
	}
	steps = append(steps, append([]string{"rm"}, ids...))
	m.status = fmt.Sprintf("deleting %d containers in %s", len(ids), project)
	return m, tea.Batch(m.composeActionCmd(project, "delete all", steps), spinnerTick())
}

// composeActionCmd runs docker steps in order and stops at the first failure.
func (m *model) composeActionCmd(project, label string, steps [][]string) tea.Cmd {
	requestID := m.trackAction(activeAction{containerID: composeActionKey(project), label: label})
	backend := m.currentBackend()
	profileName := m.currentProfileName()
	return func() tea.Msg {
		for _, args := range steps {
			if err := backend.Action(profileName, "docker", args...); err != nil {
				return actionMsg{requestID: requestID, label: label, err: err}
			}
		}
		return actionMsg{requestID: requestID, label: label}
	}
}
