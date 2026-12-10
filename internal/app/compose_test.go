package app

import (
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func composeModel(backend *fakeBackend) model {
	m := newModel(backend, func() tea.Cmd { return nil })
	m.width, m.height = 100, 24
	m.profiles = []profile{{Name: "default", Status: "Running"}}
	m.containers = []container{
		{ID: "api", Name: "shop-api-1", ComposeProject: "shop", ComposeService: "api", State: "running"},
		{ID: "db", Name: "shop-db-1", ComposeProject: "shop", ComposeService: "db", State: "exited"},
		{ID: "web", Name: "shop-web-1", ComposeProject: "shop", ComposeService: "web", State: "running"},
		{ID: "other", Name: "other-1", ComposeProject: "other", State: "running"},
		{ID: "solo", Name: "solo", State: "running"},
	}
	m.containerIndex = m.findGroupItem("shop")
	return m
}

func pressRune(t *testing.T, m model, r rune) (model, tea.Cmd) {
	t.Helper()
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	return updated.(model), cmd
}

// runAction executes the action command inside a batch and returns its result.
func runAction(t *testing.T, cmd tea.Cmd) actionMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command dispatched")
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			if c == nil {
				continue
			}
			if action, ok := c().(actionMsg); ok {
				return action
			}
		}
		t.Fatal("batch has no action command")
	}
	return msg.(actionMsg)
}

func TestStopComposeProjectStopsOnlyItsRunningContainers(t *testing.T) {
	backend := &fakeBackend{}
	m := composeModel(backend)
	m.searchQuery = "api"
	m.containerIndex = m.findGroupItem("shop")
	got, cmd := pressRune(t, m, 'X')
	if !got.composeBusy("shop") {
		t.Fatal("stop all not tracked as active")
	}
	if _, again := pressRune(t, got, 'X'); again != nil {
		t.Fatal("second stop all dispatched while the first runs")
	}
	if msg := runAction(t, cmd); msg.err != nil {
		t.Fatal(msg.err)
	}
	want := [][]string{{"docker", "stop", "api", "web"}}
	if !reflect.DeepEqual(backend.actionLog, want) {
		t.Fatalf("actions = %v, want %v", backend.actionLog, want)
	}
}

func TestStopComposeProjectWithNothingRunning(t *testing.T) {
	m := composeModel(&fakeBackend{})
	m.containers = m.containers[1:2]
	m.containerIndex = m.findGroupItem("shop")
	got, cmd := pressRune(t, m, 'X')
	if cmd != nil || got.status != "no running containers in shop" {
		t.Fatalf("status %q cmd %v", got.status, cmd != nil)
	}
}

func TestStopComposeProjectIgnoredOnContainerRow(t *testing.T) {
	backend := &fakeBackend{}
	m := composeModel(backend)
	m.containerIndex = m.findContainerItem("api")
	if _, cmd := pressRune(t, m, 'X'); cmd != nil {
		t.Fatal("X on a container row dispatched an action")
	}
}

func TestDeleteComposeProjectForceRemovesAll(t *testing.T) {
	backend := &fakeBackend{}
	m := composeModel(backend)
	got, cmd := pressRune(t, m, 'd')
	if cmd != nil || !got.confirmDelete || got.deleteGroup != "shop" {
		t.Fatalf("confirm = %t group %q", got.confirmDelete, got.deleteGroup)
	}
	view := got.View()
	if !strings.Contains(view, "delete compose project?") || !strings.Contains(view, "Remove all 3 containers in shop?") || !strings.Contains(view, "2 running containers are force-removed.") {
		t.Fatalf("dialog missing project summary:\n%s", view)
	}
	got, cmd = pressRune(t, got, 'y')
	if got.confirmDelete || got.deleteGroup != "" {
		t.Fatal("confirmation still open after y")
	}
	if msg := runAction(t, cmd); msg.err != nil {
		t.Fatal(msg.err)
	}
	want := [][]string{{"docker", "rm", "-f", "api", "db", "web"}}
	if !reflect.DeepEqual(backend.actionLog, want) {
		t.Fatalf("actions = %v, want %v", backend.actionLog, want)
	}
}

func TestDeleteOnComposeContainerRemovesWholeProject(t *testing.T) {
	backend := &fakeBackend{}
	m := composeModel(backend)
	m.containerIndex = m.findContainerItem("db")
	got, _ := pressRune(t, m, 'd')
	if !got.confirmDelete || got.deleteGroup != "shop" || got.deleteID != "" {
		t.Fatalf("confirm = %t group %q id %q", got.confirmDelete, got.deleteGroup, got.deleteID)
	}
	got, cmd := pressRune(t, got, 'y')
	if msg := runAction(t, cmd); msg.err != nil {
		t.Fatal(msg.err)
	}
	want := [][]string{{"docker", "rm", "-f", "api", "db", "web"}}
	if !reflect.DeepEqual(backend.actionLog, want) {
		t.Fatalf("actions = %v, want %v", backend.actionLog, want)
	}
}

func TestDeleteComposeProjectCanceledWhenProjectDisappears(t *testing.T) {
	m := composeModel(&fakeBackend{})
	got, _ := pressRune(t, m, 'd')
	updated, _ := got.Update(refreshMsg{profileName: "default", requestID: got.refreshID + 1, profiles: got.profiles, containers: got.containers[3:]})
	got = updated.(model)
	if got.confirmDelete || got.status != "delete canceled: project changed" {
		t.Fatalf("confirm %t status %q", got.confirmDelete, got.status)
	}
}

func TestDeleteComposeProjectCancel(t *testing.T) {
	backend := &fakeBackend{}
	m := composeModel(backend)
	got, _ := pressRune(t, m, 'd')
	got, cmd := pressRune(t, got, 'n')
	if cmd != nil || got.confirmDelete || got.deleteGroup != "" || backend.actionCalls != 0 {
		t.Fatal("cancel did not clear the project delete")
	}
}

func TestActionMenuOffersComposeProjectActions(t *testing.T) {
	m := composeModel(&fakeBackend{})
	labels := map[string]bool{}
	for _, item := range m.actionMenuItems() {
		labels[item.label] = item.enabled
	}
	if !labels["stop all containers in shop"] || !labels["delete all containers in shop"] {
		t.Fatalf("menu = %v", labels)
	}
}
