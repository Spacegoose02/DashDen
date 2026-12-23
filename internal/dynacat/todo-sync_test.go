package dynacat

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// todoList reads "milk, eggs*" as two tasks, the second one checked.
func todoList(s string) []todoTask {
	tasks := []todoTask{}
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tasks = append(tasks, todoTask{Text: strings.TrimSuffix(t, "*"), Checked: strings.HasSuffix(t, "*")})
		}
	}
	return tasks
}

func TestMergeTodoTasks(t *testing.T) {
	for _, c := range []struct{ name, base, mine, stored, want string }{
		{"nobody else changed it", "a, b", "b, a, c", "a, b", "b, a, c"},
		{"added to a list that never loaded", "", "call school", "milk, eggs", "call school, milk, eggs"},
		{"both added", "milk", "milk, mine", "milk, theirs", "milk, mine, theirs"},
		{"removed here, added there", "a, b", "a", "a, b, c", "a, c"},
		{"removed there, checked here", "a, b", "a, b*", "a", "a"},
		{"checked here, added there", "a, b", "a, b*", "a, b, c", "a, b*, c"},
		{"checked there, added here", "a", "a, b", "a*", "a*, b"},
		{"unchecked here", "a*", "a", "a*, b", "a, b"},
		{"reworded here", "a, b, c", "a, bb, c", "a, b, c, d", "a, bb, c, d"},
		{"same save twice", "a", "a, b", "a, b", "a, b"},
		{"same removal twice", "a, b", "a", "a", "a"},
		{"one of two alike removed", "a, a", "a", "a, a, b", "a, b"},
		{"emptied here, added there", "a, b", "", "a, b, c", "c"},
	} {
		got := mergeTodoTasks(todoList(c.base), todoList(c.mine), todoList(c.stored))
		if !slices.Equal(got, todoList(c.want)) {
			t.Errorf("%s: got %v, want %s", c.name, got, c.want)
		}
	}
}

func TestSyncTasksKeepsEveryonesChanges(t *testing.T) {
	s := newTodoStorage(filepath.Join(t.TempDir(), "todo.db"))
	defer s.close()
	base := todoList("milk")
	if err := s.saveTasks("l", base); err != nil {
		t.Fatal(err)
	}

	done := make(chan error)
	names := []string{"a", "b", "c", "d", "e", "f"}
	for _, n := range names {
		go func() {
			_, _, err := s.syncTasks("l", base, todoList("milk, "+n))
			done <- err
		}()
	}
	for range names {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.loadTasks("l")
	if len(got) != 1+len(names) {
		t.Fatalf("lost a change: %v", got)
	}

	if _, changed, _ := s.syncTasks("l", got, got); changed {
		t.Error("nothing changed")
	}
}
