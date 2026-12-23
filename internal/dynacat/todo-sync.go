package dynacat

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
)

// Saving a to-do list used to replace the whole list with whatever the
// screen showed. A screen that had failed to load it, or hadn't heard of a
// change made elsewhere, wiped other people's tasks. A screen now sends the
// list it started from along with the list it has, and only the difference
// is applied. Sending the same change twice does nothing the second time, so
// a screen can safely try again when it isn't sure a save arrived.

type todoSyncRequest struct {
	Base  []todoTask `json:"base"`
	Tasks []todoTask `json:"tasks"`
}

// todoKey tells tasks apart. They have no id, so it's the text, and a count
// for tasks with the same text.
type todoKey struct {
	text string
	nth  int
}

func keyTodoTasks(tasks []todoTask) ([]todoKey, map[todoKey]todoTask) {
	seen := map[string]int{}
	keys := make([]todoKey, len(tasks))
	byKey := make(map[todoKey]todoTask, len(tasks))
	for i, t := range tasks {
		keys[i] = todoKey{t.Text, seen[t.Text]}
		seen[t.Text]++
		byKey[keys[i]] = t
	}
	return keys, byKey
}

// mergeTodoTasks applies the changes a screen made (base to mine) to the
// list as it's stored now.
func mergeTodoTasks(base, mine, stored []todoTask) []todoTask {
	if slices.Equal(base, stored) {
		return mine
	}

	_, inBase := keyTodoTasks(base)
	mineKeys, inMine := keyTodoTasks(mine)
	storedKeys, inStored := keyTodoTasks(stored)

	result := make([]todoKey, 0, len(stored)+len(mine))
	for _, k := range storedKeys {
		_, had := inBase[k]
		_, has := inMine[k]
		if had && !has {
			continue // removed on this screen
		}
		result = append(result, k)
	}

	for i, k := range mineKeys {
		_, had := inBase[k]
		_, there := inStored[k]
		if had || there {
			continue
		}
		// New on this screen: goes after the task it follows there.
		at := 0
		for j := i - 1; j >= 0; j-- {
			if p := slices.Index(result, mineKeys[j]); p >= 0 {
				at = p + 1
				break
			}
		}
		result = slices.Insert(result, at, k)
	}

	merged := make([]todoTask, len(result))
	for i, k := range result {
		task, there := inStored[k]
		own, has := inMine[k]
		old, had := inBase[k]
		if !there || (has && had && own.Checked != old.Checked) {
			task = own
		}
		merged[i] = task
	}
	return merged
}

// syncTasks merges a screen's changes into the stored list and returns the
// result, and whether it differs from what was stored.
func (s *todoStorage) syncTasks(listID string, base, mine []todoTask) ([]todoTask, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	stored, err := s.loadTasks(listID)
	if err != nil {
		return nil, false, err
	}
	merged := mergeTodoTasks(base, mine, stored)
	if slices.Equal(merged, stored) {
		return stored, false, nil
	}
	return merged, true, s.replaceTasks(listID, merged)
}

func (a *application) handleTodoSync(w http.ResponseWriter, r *http.Request) {
	listID, ok := a.authorizeTodoRequest(w, r)
	if !ok {
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2*todoMaxBodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "the list is too long")
		return
	}
	var req todoSyncRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Tasks == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid body")
		return
	}

	merged, changed, err := a.todoStorage.syncTasks(listID, req.Base, req.Tasks)
	if err != nil {
		slog.Error("Todo sync failed", "list_id", listID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "could not save the list")
		return
	}
	if changed {
		a.pushTodoChange(r, listID)
	}
	w.Header().Set("Cache-Control", "no-store")
	if merged == nil {
		merged = []todoTask{}
	}
	writeJSON(w, http.StatusOK, merged)
}
