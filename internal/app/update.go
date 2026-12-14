package app

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

const (
	refreshInterval  = 3 * time.Second
	spinnerInterval  = 120 * time.Millisecond
	logRetryInterval = time.Second
)

func (m model) Init() tea.Cmd {
	return tea.Batch(m.refreshCmd(m.refreshID, ""), m.nextTick(), checkForUpdateCmd(), statsTick(), autoPruneTick(m.autoPruneEvery), logCleanTick(m.logCleanEvery))
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case cleanupMsg:
		m.cleanupRunning = false
		if msg.profile != m.currentProfileName() {
			return m, nil
		}
		m.confirmCleanup = false
		if msg.err != nil {
			m.err, m.status = msg.err, "cleanup failed"
			return m, nil
		}
		m.storage = storageMsg{}
		m.storageRequested = time.Time{}
		m.status = "cleanup complete"
		return m, tea.Batch(m.queueRefresh(m.currentProfileName()), m.pollStorage())
	case autoPruneTickMsg:
		return m, tea.Batch(m.autoPrune(), autoPruneTick(m.autoPruneEvery))
	case autoPruneMsg:
		m.cleanupRunning = false
		if msg.err != nil {
			m.err, m.status = msg.err, "auto-prune failed"
			return m, nil
		}
		m.storage = storageMsg{}
		m.storageRequested = time.Time{}
		m.status = "auto-pruned " + strings.Join(msg.profiles, ", ")
		return m, tea.Batch(m.queueRefresh(m.currentProfileName()), m.pollStorage())
	case logCleanTickMsg:
		return m, tea.Batch(m.cleanLogs(), logCleanTick(m.logCleanEvery))
	case logCleanMsg:
		if len(msg.pending) > 0 {
			m.status = fmt.Sprintf("removing log files: %d done, %d left", msg.removed+msg.failed, len(msg.pending))
			return m, removeLogBatch(msg)
		}
		m.logCleanRunning = false
		m.status = fmt.Sprintf("removed %d log files", msg.removed)
		if msg.failed > 0 {
			m.status += fmt.Sprintf(" (%d failed)", msg.failed)
		}
		return m, nil
	case statsTickMsg:
		return m, tea.Batch(m.pollStats(), m.pollStorage(), statsTick())
	case storageMsg:
		m.storageBusy = false
		if msg.profile == m.currentProfileName() {
			m.storage = msg
		}
		return m, nil
	case statsMsg:
		m.statsBusy = false
		if msg.aggregate {
			if msg.profile == m.currentProfileName() {
				m.overall = msg
			}
			return m, nil
		}
		c := m.selectedContainer()
		if c != nil && isRunning(c.State) && msg.id == c.ID && msg.profile == m.currentProfileName() {
			m.stats = msg
		}
		return m, nil

	case tea.KeyMsg:
		return m.key(msg)
	case tea.MouseMsg:
		return m.mouse(msg)
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case refreshMsg:
		if msg.requestID != 0 {
			if msg.requestID < m.appliedRefreshID {
				return m, nil
			}
			if len(m.profiles) > 0 && msg.profileName != "" && msg.profileName != m.currentProfileName() {
				return m, nil
			}
			m.appliedRefreshID = msg.requestID
		}
		if msg.listFailed {
			m.err = msg.err
			if !m.hasActiveActions() {
				m.status = "connection error"
			}
			return m, m.trackIdle()
		}
		oldID := m.selectedID()
		oldGroup := m.selectedGroupName()
		activeProfileName := m.currentProfileName()
		previousErr, previousStatus := m.err, m.status
		m.profiles, m.containers, m.err = msg.profiles, msg.containers, msg.err
		m.syncExpanded()
		if index := findProfile(m.profiles, activeProfileName); index >= 0 {
			m.profileIndex = index
		} else if index := findProfile(m.profiles, msg.profileName); index >= 0 {
			m.profileIndex = index
		} else if m.profileIndex >= len(m.profiles) {
			m.profileIndex = max(0, len(m.profiles)-1)
		}
		if len(m.containers) == 0 {
			m.containerIndex = 0
		} else if index := m.findContainerItem(oldID); index >= 0 {
			m.containerIndex = index
		} else if index := m.findGroupItem(oldGroup); index >= 0 {
			m.containerIndex = index
		} else if oldID == "" && oldGroup == "" {
			m.containerIndex = m.firstContainerItem()
		} else if items := m.listItems(); m.containerIndex >= len(items) {
			m.containerIndex = len(items) - 1
		}
		if m.hasActiveActions() {
			// Keep the in-progress action visible while background refreshes run.
		} else if m.err != nil {
			m.status = "connection error"
		} else if oldID == m.selectedID() && previousStatus == "logs failed" && previousErr != nil {
			m.err, m.status = previousErr, previousStatus
		} else {
			m.status = "ready"
		}
		m.validateDeleteConfirmation()
		autoStopCmd := m.trackIdle()
		if oldID != m.selectedID() {
			m.stopLogs()
			m.resetLogs()
			if m.selectedID() != "" {
				var err error
				m.reader, err = m.currentBackend().OpenLogs(m.currentProfileName(), m.selectedID(), m.tailRequest())
				if err != nil {
					m.err, m.status = err, "logs failed"
					return m, autoStopCmd
				}
				return m, tea.Batch(m.readLogsCmd(), autoStopCmd)
			}
		}
		return m, autoStopCmd
	case actionMsg:
		action, ok := m.activeActions[msg.requestID]
		if !ok {
			return m, nil
		}
		delete(m.activeActions, msg.requestID)
		if msg.err != nil {
			m.err, m.status = msg.err, action.label+" failed"
		} else {
			m.err, m.status = nil, action.label+" complete"
		}
		return m, m.queueRefresh(m.currentProfileName())
	case tickMsg:
		return m, tea.Batch(m.queueRefresh(m.currentProfileName()), m.nextTick())
	case spinnerTickMsg:
		if !m.hasActiveActions() {
			return m, nil
		}
		m.spinnerFrame = (m.spinnerFrame + 1) % len(spinnerFrames)
		return m, spinnerTick()
	case updateCheckMsg:
		m.updateVersion = msg.version
	case logsMsg:
		if msg.reader != m.reader {
			return m, nil
		}
		if len(msg.data) > 0 {
			m.appendLogs(string(msg.data))
		}
		if msg.err != nil && !errors.Is(msg.err, io.EOF) {
			m.err, m.status = msg.err, "logs failed"
		}
		if msg.done {
			m.reader = nil
			partial := strings.TrimSpace(m.logPartial)
			m.finishLogs()
			if msg.err != nil && partial == "" && len(m.logs) > 0 {
				partial = strings.TrimSpace(m.logs[len(m.logs)-1])
			}
			if msg.err != nil && partial != "" {
				msg.err = fmt.Errorf("%w: %s", msg.err, partial)
			}
			if msg.err != nil && !errors.Is(msg.err, io.EOF) {
				m.err, m.status = msg.err, "logs failed"
				m.follow = false
			}
			if m.logFromStart {
				m.logScroll = len(m.logs)
				m.logFromStart = false
			}
			if m.follow {
				// docker logs --follow exits when the container stops; keep
				// following and reconnect so a restart resumes the stream.
				return m, logRetryTick()
			}
			return m, nil
		}
		return m, m.readLogsCmd()
	case execDoneMsg:
		m.err, m.status = nil, "ready"
		if msg.err != nil && shellFailed(msg.err) {
			m.err, m.status = msg.err, "shell failed"
		}
		return m, m.queueRefresh(m.currentProfileName())
	case logRetryMsg:
		if !m.follow || m.reader != nil {
			return m, nil
		}
		c := m.selectedContainer()
		if c == nil {
			// Follow stays armed; selecting a container opens its own stream.
			return m, nil
		}
		if !isRunning(c.State) && !strings.EqualFold(c.State, "restarting") {
			return m, logRetryTick()
		}
		return m, m.resumeFollowLogs()
	}
	return m, nil
}

func (m model) key(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		m.stopLogs()
		return m, tea.Quit
	}
	if m.confirmCleanup {
		switch key {
		case "y":
			m.confirmCleanup = false
			return m, m.cleanupCmd()
		case "enter":
			if m.cleanupChoice == 1 {
				m.confirmCleanup = false
				return m, m.cleanupCmd()
			}
			m.confirmCleanup = false
		case "up", "k":
			m.cleanupChoice = 0
		case "down", "j":
			m.cleanupChoice = 1
		case "n", "esc", "q", "c":
			m.confirmCleanup = false
		}
		return m, nil
	}
	if m.usageOverview {
		if key == "c" && !m.cleanupRunning {
			m.confirmCleanup, m.cleanupChoice = true, 0
			return m, nil
		}
		if key == "esc" || key == "q" || key == "u" || key == "?" {
			m.usageOverview = false
		}
		return m, nil
	}
	if m.logSearchEditing {
		return m.logSearchKey(msg)
	}
	if m.searchEditing {
		return m.searchKey(msg)
	}
	if m.actionMenu {
		return m.actionMenuKey(msg)
	}
	if m.confirmDelete {
		switch key {
		case "y":
			return m.dispatchDelete()
		case "enter":
			if m.deleteChoice == 1 {
				return m.dispatchDelete()
			}
			m.cancelDeleteConfirmation("ready")
		case "up", "k":
			m.deleteChoice = 0
		case "down", "j":
			m.deleteChoice = 1
		case "n", "esc", "q":
			m.cancelDeleteConfirmation("ready")
		}
		return m, nil
	}

	switch key {
	case "c":
		m.usageOverview, m.confirmCleanup, m.cleanupChoice = true, true, 0
		return m, tea.Batch(m.pollStats(), m.pollStorage())
	case "u":
		m.usageOverview = true
		return m, tea.Batch(m.pollStats(), m.pollStorage())
	case "L":
		m.logSearchEditing, m.logSearchBefore, m.focus = true, m.logQuery, 1
		m.pauseLogs()
	case "T":
		m.logTimestamps = !m.logTimestamps
		m.status = "log timestamps " + onOff(m.logTimestamps)
		m.persistSetting(func(s *settings) { s.LogTimestamps = m.logTimestamps })
	case "w":
		m.logWrap = !m.logWrap
		m.status = "log wrap " + onOff(m.logWrap)
		m.persistSetting(func(s *settings) { s.LogWrap = m.logWrap })
	case "/":
		m.searchEditing, m.searchBefore = true, m.searchQuery
		m.focus = 0
	case "R":
		oldID := m.selectedID()
		m.runningOnly = !m.runningOnly
		return m, m.filterSelection(oldID)
	case "esc":
		oldID := m.selectedID()
		m.searchQuery, m.runningOnly = "", false
		return m, m.filterSelection(oldID)
	case "?":
		m.actionMenu = true
		m.actionIndex = 0
	case "q", "ctrl+c":
		m.stopLogs()
		return m, tea.Quit
	case "tab", "left", "right":
		m.focus = 1 - m.focus
	case "[", "]":
		if len(m.profiles) > 1 {
			if key == "[" {
				m.profileIndex = (m.profileIndex + len(m.profiles) - 1) % len(m.profiles)
			} else {
				m.profileIndex = (m.profileIndex + 1) % len(m.profiles)
			}
			m.cancelDeleteConfirmation("ready")
			m.stopLogs()
			m.containers = nil
			m.resetLogs()
			m.follow = false
			m.status = "switching to " + m.currentProfileName()
			return m, m.queueRefresh(m.currentProfileName())
		}
	case "up", "k":
		if m.focus == 0 && m.containerIndex > 0 {
			m.containerIndex--
			return m, m.reloadSelectedLogs()
		}
	case "down", "j":
		if m.focus == 0 && m.containerIndex < len(m.listItems())-1 {
			m.containerIndex++
			return m, m.reloadSelectedLogs()
		}
	case "r":
		m.status = "refreshing"
		return m, m.queueRefresh(m.currentProfileName())
	case "a":
		if m.autoStopPinned {
			m.status = "idle auto-stop is set by " + autoStopEnv
			return m, nil
		}
		m.autoStop = !m.autoStop
		saved := "off"
		m.status = "idle auto-stop off"
		if m.autoStop {
			saved = m.autoStopAfter.String()
			m.status = "idle auto-stop on (" + formatCountdown(m.autoStopAfter) + ")"
		} else {
			m.clearIdle()
		}
		m.persistSetting(func(s *settings) { s.AutoStop = saved })
	case "m":
		if !menubarSupported {
			return m, nil
		}
		toggle := spawnMenubar
		if m.menubar {
			toggle = stopMenubar
		}
		if err := toggle(); err != nil {
			m.err, m.status = err, "menu bar toggle failed"
			return m, nil
		}
		m.menubar = !m.menubar
		m.status = "menu bar item " + onOff(m.menubar)
		m.persistSetting(func(s *settings) { s.Menubar = new(m.menubar) })
	case "s":
		if m.explainProfileBusy() {
			return m, nil
		}
		if p := m.currentProfile(); p != nil && isRunning(p.Status) {
			m.status = p.Name + " is already running (S restarts it)"
			return m, nil
		}
		name := m.currentProfileName()
		m.status = "starting " + name
		command := m.actionCmd(name, "start", "colima", "start", "--profile", name)
		return m, tea.Batch(command, spinnerTick())
	case "x":
		if m.explainProfileBusy() {
			return m, nil
		}
		p := m.currentProfile()
		if p == nil || !isRunning(p.Status) {
			m.status = m.currentProfileName() + " is not running"
			return m, nil
		}
		m.status = "stopping " + p.Name
		command := m.actionCmd(p.Name, "stop", "colima", "stop", "--profile", p.Name)
		return m, tea.Batch(command, spinnerTick())
	case "S":
		if m.explainProfileBusy() {
			return m, nil
		}
		p := m.currentProfile()
		if p == nil || !isRunning(p.Status) {
			m.status = m.currentProfileName() + " is not running (s starts it)"
			return m, nil
		}
		m.status = "restarting " + p.Name
		command := m.actionCmd(p.Name, "restart", "colima", "restart", "--profile", p.Name)
		return m, tea.Batch(command, spinnerTick())
	case "e":
		if c := m.selectedContainer(); c != nil {
			if action, active := m.activeContainerAction(c.ID); active {
				m.status = actionProgressLabel(action.label) + " " + c.Name
				return m, nil
			}
			if !isRunning(c.State) {
				m.status = "start the container before opening a shell"
				return m, nil
			}
			m.status = "shell: " + c.listName()
			shell := m.currentBackend().Shell(m.currentProfileName(), c.ID)
			return m, tea.ExecProcess(shell, func(err error) tea.Msg { return execDoneMsg{err: err} })
		}
	case "t":
		if c := m.selectedContainer(); c != nil {
			if action, active := m.activeContainerAction(c.ID); active {
				m.status = actionProgressLabel(action.label) + " " + c.Name
				return m, nil
			}
			m.status = "restarting " + c.Name
			command := m.actionCmd(m.currentProfileName(), "restart", "docker", "restart", c.ID)
			return m, tea.Batch(command, spinnerTick())
		}
	case "enter":
		if item := m.selectedItem(); item != nil && item.groupHeader {
			m.toggleSelectedGroup()
		} else if c := m.selectedContainer(); c != nil {
			if action, active := m.activeContainerAction(c.ID); active {
				m.status = actionProgressLabel(action.label) + " " + c.Name
				return m, nil
			}
			verb := "stop"
			if c.State != "running" {
				verb = "start"
			}
			m.status = map[string]string{"start": "starting ", "stop": "stopping "}[verb] + c.Name
			command := m.actionCmd(m.currentProfileName(), verb, "docker", verb, c.ID)
			return m, tea.Batch(command, spinnerTick())
		}
	case "X":
		return m.stopSelectedGroup()
	case "d":
		if m.deleteGroupName() != "" {
			return m.confirmGroupDelete()
		}
		if c := m.selectedContainer(); c != nil {
			if action, active := m.activeContainerAction(c.ID); active {
				m.status = actionProgressLabel(action.label) + " " + c.Name
				return m, nil
			}
			m.confirmDelete = true
			m.deleteProfile, m.deleteID = m.currentProfileName(), c.ID
			m.deleteChoice = 0
			m.status = "delete " + c.Name + "? y/n"
		}
	case "y":
		return m.copySelectedDetails()
	case "Y":
		return m.copyFilteredLogs()
	case "l":
		return m, m.reloadSelectedLogs()
	case "z":
		if m.selectedContainer() != nil {
			m.clearLogs()
		}
	case "f":
		if m.follow {
			m.pauseLogs()
			return m, nil
		}
		m.follow = true
		return m, m.reloadSelectedLogs()
	case "home":
		m.follow = false
		m.status = "loading all logs"
		return m, m.reloadSelectedLogs(true)
	case "pgup", "pgdown", "end":
		m.pauseLogs()
		m.scrollLogs(key)
	}
	return m, nil
}

func (m model) dispatchDelete() (tea.Model, tea.Cmd) {
	if m.deleteGroup != "" {
		return m.dispatchGroupDelete()
	}
	if c := m.deleteTarget(); c != nil {
		m.confirmDelete = false
		m.deleteProfile, m.deleteID, m.deleteChoice = "", "", 0
		m.status = "deleting " + c.Name
		return m, m.actionCmd(m.currentProfileName(), "delete", "docker", "rm", "-f", c.ID)
	}
	m.cancelDeleteConfirmation("delete canceled: container changed")
	return m, nil
}

func (m model) actionMenuItems() []actionMenuItem {
	profile := m.currentProfile()
	profileLabel, profileShortcut := "start colima", "s"
	if profile != nil && isRunning(profile.Status) {
		profileLabel, profileShortcut = "stop colima", "x"
	}

	container := m.selectedContainer()
	containerBusy := false
	if container != nil {
		_, containerBusy = m.activeContainerAction(container.ID)
	}
	containerName := "selected container"
	if container != nil {
		containerName = container.listName()
	}
	containerLabel := "start/stop selected container"
	if container != nil {
		if container.State == "running" {
			containerLabel = "stop " + containerName
		} else {
			containerLabel = "start " + containerName
		}
	}
	group := m.selectedGroupName()
	groupBusy := group != "" && m.composeBusy(group)
	groupName := "selected compose project"
	if group != "" {
		groupName = group
	}
	deleteGroup := m.deleteGroupName()
	deleteGroupName := "selected compose project"
	if deleteGroup != "" {
		deleteGroupName = deleteGroup
	}
	followLabel := "follow logs for " + containerName
	if m.follow {
		followLabel = "pause logs for " + containerName
	}

	autoStopLabel := "enable idle auto-stop (" + formatCountdown(m.autoStopAfter) + ")"
	if m.autoStop {
		autoStopLabel = "disable idle auto-stop (" + formatCountdown(m.autoStopAfter) + ")"
	}

	items := []actionMenuItem{
		{label: profileLabel, shortcut: profileShortcut, enabled: !m.hasActiveProfileAction()},
		{label: "restart colima", shortcut: "S", enabled: !m.hasActiveProfileAction() && profile != nil && isRunning(profile.Status)},
		{label: autoStopLabel, shortcut: "a", enabled: true},
		{label: containerLabel, shortcut: "enter", enabled: container != nil && !containerBusy},
		{label: "restart " + containerName, shortcut: "t", enabled: container != nil && !containerBusy},
		{label: "open shell in " + containerName, shortcut: "e", enabled: container != nil && !containerBusy && container.State == "running"},
		{label: "delete " + containerName, shortcut: "d", enabled: container != nil && container.ComposeProject == "" && !containerBusy},
		{label: "stop all containers in " + groupName, shortcut: "X", enabled: group != "" && !groupBusy && len(m.composeIDs(group, true)) > 0},
		{label: "delete all containers in " + deleteGroupName, shortcut: "d", enabled: deleteGroup != "" && !m.composeBusy(deleteGroup)},
		{label: "reload logs for " + containerName, shortcut: "l", enabled: container != nil},
		{label: followLabel, shortcut: "f", enabled: container != nil},
		{label: "load all logs for " + containerName, shortcut: "home", enabled: container != nil},
		{label: "copy details for " + containerName, shortcut: "y", enabled: container != nil},
		{label: "copy logs to clipboard", shortcut: "Y", enabled: container != nil && len(m.logs) > 0},
		{label: "clear logs for " + containerName, shortcut: "z", enabled: container != nil && len(m.logs) > 0},
		{label: "search log text", shortcut: "L", enabled: container != nil},
		{label: "toggle log timestamps", shortcut: "T", enabled: true},
		{label: map[bool]string{false: "wrap long log lines", true: "trim long log lines"}[m.logWrap], shortcut: "w", enabled: true},
		{label: "clean up reclaimable docker storage", shortcut: "c", enabled: !m.cleanupRunning},
		{label: "docker usage overview", shortcut: "u", enabled: true},
		{label: "refresh", shortcut: "r", enabled: true},
		{label: "search containers", shortcut: "/", enabled: true},
		{label: map[bool]string{false: "show running only", true: "show all states"}[m.runningOnly], shortcut: "R", enabled: true},
	}
	if menubarSupported {
		label := map[bool]string{false: "enable macOS menu bar item", true: "disable macOS menu bar item"}[m.menubar]
		items = slices.Insert(items, 2, actionMenuItem{label: label, shortcut: "m", enabled: true})
	}
	return items
}

func (m model) actionMenuKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	items := m.actionMenuItems()
	if len(items) == 0 {
		m.actionMenu = false
		return m, nil
	}
	if m.actionIndex >= len(items) {
		m.actionIndex = len(items) - 1
	}
	switch key {
	case "esc", "?", "q":
		m.actionMenu = false
		return m, nil
	case "up", "k":
		m.actionIndex = (m.actionIndex + len(items) - 1) % len(items)
		return m, nil
	case "down", "j":
		m.actionIndex = (m.actionIndex + 1) % len(items)
		return m, nil
	case "enter":
		item := items[m.actionIndex]
		if !item.enabled {
			return m, nil
		}
		m.actionMenu = false
		return m.key(shortcutKey(item.shortcut))
	}

	m.actionMenu = false
	return m.key(msg)
}

func onOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

func shortcutKey(shortcut string) tea.KeyMsg {
	switch shortcut {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "home":
		return tea.KeyMsg{Type: tea.KeyHome}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(shortcut)}
}

func (m *model) validateDeleteConfirmation() {
	if !m.confirmDelete {
		return
	}
	if m.deleteGroup != "" {
		if m.deleteProfile != m.currentProfileName() || len(m.composeIDs(m.deleteGroup, false)) == 0 {
			m.cancelDeleteConfirmation("delete canceled: project changed")
		}
		return
	}
	if m.deleteTarget() == nil {
		m.cancelDeleteConfirmation("delete canceled: container changed")
	}
}

func (m model) deleteTarget() *container {
	if !m.confirmDelete || m.deleteProfile != m.currentProfileName() {
		return nil
	}
	for index := range m.containers {
		if m.containers[index].ID == m.deleteID {
			return &m.containers[index]
		}
	}
	return nil
}

func (m *model) cancelDeleteConfirmation(status string) {
	m.confirmDelete = false
	m.deleteProfile, m.deleteID, m.deleteGroup, m.deleteChoice = "", "", "", 0
	m.status = status
}

func (m *model) queueRefresh(profileName string) tea.Cmd {
	m.refreshID++
	return m.refreshCmd(m.refreshID, profileName)
}

func findProfile(profiles []profile, name string) int {
	for index, p := range profiles {
		if p.Name == name {
			return index
		}
	}
	return -1
}

func (m model) refreshCmd(requestID uint64, profileName string) tea.Cmd {
	backend := m.currentBackend()
	return func() tea.Msg {
		profiles, err := backend.Profiles()
		if err != nil {
			name := profileName
			if name == "" {
				name = "default"
			}
			return refreshMsg{profileName: name, requestID: requestID, err: err, listFailed: true}
		}
		name := profileName
		if name == "" {
			name = "default"
			if len(profiles) > 0 {
				name = profiles[0].Name
			}
		}
		containers, dockerErr := backend.Containers(name)
		for _, p := range profiles {
			if p.Name == name && !isRunning(p.Status) {
				dockerErr = nil
				break
			}
		}
		return refreshMsg{profileName: name, requestID: requestID, profiles: profiles, containers: containers, err: dockerErr}
	}
}

func defaultTick() tea.Cmd {
	return tea.Tick(refreshInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func spinnerTick() tea.Cmd {
	return tea.Tick(spinnerInterval, func(t time.Time) tea.Msg { return spinnerTickMsg(t) })
}

func logRetryTick() tea.Cmd {
	return tea.Tick(logRetryInterval, func(time.Time) tea.Msg { return logRetryMsg{} })
}

// shellFailed separates real exec failures from the user's own shell exit
// status: 126/127 mean no shell could be started inside the container.
func shellFailed(err error) bool {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitCode()
		return code == 126 || code == 127
	}
	return true
}

func (m model) hasActiveActions() bool {
	return len(m.activeActions) > 0
}

func (m model) activeContainerAction(id string) (activeAction, bool) {
	for _, action := range m.activeActions {
		if action.containerID == id {
			return action, true
		}
	}
	return activeAction{}, false
}

func (m model) hasActiveProfileAction() bool {
	_, ok := m.activeProfileAction()
	return ok
}

func (m model) activeProfileAction() (activeAction, bool) {
	for _, action := range m.activeActions {
		if action.containerID == "" {
			return action, true
		}
	}
	return activeAction{}, false
}

// explainProfileBusy reports in the status bar why a colima key was ignored.
func (m *model) explainProfileBusy() bool {
	action, ok := m.activeProfileAction()
	if ok {
		m.status = "colima is busy: " + action.label + " still running"
	}
	return ok
}

func (m *model) actionCmd(profileName, label, command string, args ...string) tea.Cmd {
	action := activeAction{label: label}
	if command == "docker" && len(args) > 1 {
		action.containerID = args[len(args)-1]
	}
	requestID := m.trackAction(action)
	backend := m.currentBackend()
	return func() tea.Msg {
		return actionMsg{requestID: requestID, label: label, err: backend.Action(profileName, command, args...)}
	}
}

func (m *model) trackAction(action activeAction) uint64 {
	m.nextActionID++
	if m.activeActions == nil {
		m.activeActions = make(map[uint64]activeAction)
	}
	m.activeActions[m.nextActionID] = action
	return m.nextActionID
}

// Preserve the selected identity when possible; never reuse a filtered row index.
func (m *model) filterSelection(oldID string) tea.Cmd {
	if index := m.findContainerItem(oldID); index >= 0 {
		m.containerIndex = index
	} else {
		m.containerIndex = m.firstContainerItem()
	}
	if oldID != m.selectedID() {
		return m.reloadSelectedLogs()
	}
	return nil
}

func (m model) searchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	oldID := m.selectedID()
	switch msg.Type {
	case tea.KeyEnter:
		m.searchEditing = false
	case tea.KeyEsc:
		m.searchQuery, m.searchEditing = m.searchBefore, false
	case tea.KeyBackspace, tea.KeyDelete:
		runes := []rune(m.searchQuery)
		if len(runes) > 0 {
			m.searchQuery = string(runes[:len(runes)-1])
		}
	case tea.KeyCtrlU:
		m.searchQuery = ""
	case tea.KeySpace:
		m.searchQuery += " "
	case tea.KeyRunes:
		if len([]rune(m.searchQuery))+len(msg.Runes) <= 256 {
			m.searchQuery += string(msg.Runes)
		}
	}
	return m, m.filterSelection(oldID)
}
