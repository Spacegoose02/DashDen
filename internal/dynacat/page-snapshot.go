package dynacat

import (
	"context"
	"encoding/json"
	"html/template"
	"sync"
	"sync/atomic"
	"time"
)

// A page's lock is held while its widgets update, so a service that hangs
// used to keep everyone else waiting: live updates ran one widget at a time
// and one stuck page stopped them everywhere. Now
//
//   - each page updates on its own, with its due widgets side by side;
//   - a page that's still locked after a few seconds is served from the last
//     HTML of each widget, or a placeholder for one that has none yet.

type pageSnapshot struct {
	// updating is true while a live update runs for the page.
	updating atomic.Bool

	mu     sync.Mutex
	html   map[uint64]template.HTML
	titles map[uint64]string
}

// setTitle keeps the title for placeholders, since the widget itself may
// only be read with the page locked.
func (s *pageSnapshot) setTitle(w widget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.titles == nil {
		s.titles = map[uint64]string{}
	}
	s.titles[w.GetID()] = w.GetTitle()
}

func (s *pageSnapshot) keep(id uint64, html template.HTML) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.html == nil {
		s.html = map[uint64]template.HTML{}
	}
	s.html[id] = html
}

func (s *pageSnapshot) get(id uint64) (html template.HTML, title string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	html, ok = s.html[id]
	return html, s.titles[id], ok
}

// topLevelWidgets are the ones the page content template renders.
func (p *page) topLevelWidgets() widgets {
	all := append(widgets{}, p.HeadWidgets...)
	for c := range p.Columns {
		all = append(all, p.Columns[c].Widgets...)
	}
	return all
}

// leafWidgets are the widgets inside w that fetch something themselves: w,
// or what a group or split column holds.
func leafWidgets(w widget) widgets {
	var children widgets
	switch v := w.(type) {
	case *groupWidget:
		children = v.Widgets
	case *splitColumnWidget:
		children = v.Widgets
	default:
		return widgets{w}
	}
	var leaves widgets
	for _, child := range children {
		leaves = append(leaves, leafWidgets(child)...)
	}
	return leaves
}

func containsWidget(w widget, id uint64) bool {
	if w.GetID() == id {
		return true
	}
	switch v := w.(type) {
	case *groupWidget:
		for _, child := range v.Widgets {
			if containsWidget(child, id) {
				return true
			}
		}
	case *splitColumnWidget:
		for _, child := range v.Widgets {
			if containsWidget(child, id) {
				return true
			}
		}
	}
	return false
}

// keepSnapshotOf saves the current HTML of the widget with this id, or of
// the group it sits in. The page must be locked.
func (p *page) keepSnapshotOf(id uint64) {
	for _, w := range p.topLevelWidgets() {
		if containsWidget(w, id) {
			p.snapshot.keep(w.GetID(), w.Render())
			return
		}
	}
}

// lockWithin locks the page, giving up after wait.
func (p *page) lockWithin(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for !p.mu.TryLock() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// renderSnapshot is what RenderWidget uses while the page is locked by a
// slow update. It must not read anything an update changes.
func (p *page) renderSnapshot(w widget) template.HTML {
	html, title, ok := p.snapshot.get(w.GetID())
	if ok {
		return html
	}
	widgetsStillLoading.Store(w.GetID(), struct{}{})
	return widgetPlaceholder(w, title)
}

// pushPageUpdates updates the page's due widgets side by side and sends each
// one to the open screens as soon as it's done.
func (a *application) pushPageUpdates(ctx context.Context, pg *page) {
	pg.mu.Lock()
	defer pg.mu.Unlock()

	if ctx.Err() != nil {
		return
	}

	now := time.Now()
	var wg sync.WaitGroup
	var changed widgets

	for _, top := range pg.topLevelWidgets() {
		due := false
		for _, w := range leafWidgets(top) {
			if !w.requiresUpdate(&now) {
				continue
			}
			due = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.update(withSharedFetchMaxAge(ctx, w.getCacheDuration()))
				msg, err := json.Marshal(widgetUpdatePayload{WidgetID: w.GetID(), HTML: string(w.Render())})
				if err != nil {
					return
				}
				a.sseBroadcastWidgetUpdate(pg, w.GetID(), string(msg))
			}()
		}
		if due {
			changed = append(changed, top)
		}
	}
	wg.Wait()

	for _, top := range changed {
		pg.snapshot.keep(top.GetID(), top.Render())
	}
}
