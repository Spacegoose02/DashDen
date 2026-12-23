package dynacat

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

type mcpNoInput struct{}

type mcpPageInput struct {
	Page string `json:"page" jsonschema:"the page's slug, from list_pages"`
}

type mcpWidgetInput struct {
	Widget string `json:"widget" jsonschema:"the widget's id, from list_pages"`
}

type mcpCalendarInput struct {
	Month string `json:"month,omitempty" jsonschema:"the month as YYYY-MM, this month when left out"`
}

type mcpWidget struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
	Error string `json:"error,omitempty"`
	// Text is what the widget shows, for widgets that are mostly markup.
	Text string         `json:"text,omitempty"`
	Data map[string]any `json:"data,omitempty"`
	In   string         `json:"in,omitempty" jsonschema:"title or type of the group the widget sits in"`
}

type mcpPage struct {
	Slug    string      `json:"slug"`
	Name    string      `json:"name"`
	Widgets []mcpWidget `json:"widgets"`
}

type mcpPages struct {
	Pages []mcpPage `json:"pages"`
}

type mcpTodoList struct {
	ID       string     `json:"id"`
	Title    string     `json:"title"`
	Page     string     `json:"page"`
	Personal bool       `json:"personal" jsonschema:"true when everyone has their own list under this id"`
	Tasks    []todoTask `json:"tasks"`
}

type mcpTodoLists struct {
	Lists []mcpTodoList `json:"lists"`
}

type mcpRelease struct {
	Date        string `json:"date"`
	Title       string `json:"title"`
	Type        string `json:"type"`
	State       string `json:"state,omitempty"`
	Source      string `json:"source,omitempty"`
	Description string `json:"description,omitempty"`
}

type mcpCalendar struct {
	Month    string       `json:"month"`
	Releases []mcpRelease `json:"releases"`
}

// mcpLimits keep an answer to a size an AI app can work with.
type mcpLimits struct {
	text int
	list int
}

var (
	mcpPageLimits   = mcpLimits{text: 1000, list: 15}
	mcpWidgetLimits = mcpLimits{text: 20000, list: 100}
)

var errMCPPageBusy = errors.New("the page is still waiting for a slow service, try again in a moment")

func (s *mcpServer) canRead(user *authenticatedUser, p *page, w widget) bool {
	return s.app.canUserAccessPage(user, p) && s.app.canUserSeeWidget(user, w.GetID())
}

// visibleWidgets are the ones on the page the person can see. Widgets inside
// a group are listed on their own, with the group's name.
func (s *mcpServer) visibleWidgets(user *authenticatedUser, p *page, visit func(w widget, in string)) {
	var walk func(ws widgets, in string)
	walk = func(ws widgets, in string) {
		for _, w := range ws {
			if !s.canRead(user, p, w) {
				continue
			}
			var children widgets
			switch v := w.(type) {
			case *groupWidget:
				children = v.Widgets
			case *splitColumnWidget:
				children = v.Widgets
			default:
				visit(w, in)
				continue
			}
			name := w.GetTitle()
			if name == "" {
				name = w.GetType()
			}
			walk(children, name)
		}
	}
	walk(p.topLevelWidgets(), "")
}

func (s *mcpServer) pagesFor(user *authenticatedUser) []*page {
	var out []*page
	for i := range s.app.Config.Pages {
		if p := &s.app.Config.Pages[i]; s.app.canUserAccessPage(user, p) {
			out = append(out, p)
		}
	}
	return out
}

func (s *mcpServer) listPages(_ context.Context, user *authenticatedUser, _ mcpNoInput) (mcpPages, error) {
	out := mcpPages{Pages: []mcpPage{}}
	for _, p := range s.pagesFor(user) {
		if !p.lockWithin(mcpPageWait) {
			return mcpPages{}, errMCPPageBusy
		}
		view := mcpPage{Slug: p.Slug, Name: p.Title, Widgets: []mcpWidget{}}
		s.visibleWidgets(user, p, func(w widget, in string) {
			view.Widgets = append(view.Widgets, newMCPWidget(w, in))
		})
		p.mu.Unlock()
		out.Pages = append(out.Pages, view)
	}
	return out, nil
}

func (s *mcpServer) readPage(_ context.Context, user *authenticatedUser, in mcpPageInput) (mcpPage, error) {
	p, ok := s.app.slugToPage[in.Page]
	// A page someone may not open doesn't exist for them.
	if !ok || in.Page == "" || !s.app.canUserAccessPage(user, p) {
		return mcpPage{}, fmt.Errorf("there's no page %q, list_pages has the ones you can read", in.Page)
	}
	if !p.lockWithin(mcpPageWait) {
		return mcpPage{}, errMCPPageBusy
	}
	defer p.mu.Unlock()

	p.updateOutdatedWidgets()
	view := mcpPage{Slug: p.Slug, Name: p.Title, Widgets: []mcpWidget{}}
	s.visibleWidgets(user, p, func(w widget, group string) {
		view.Widgets = append(view.Widgets, newMCPWidgetWithContent(w, group, mcpPageLimits))
	})
	return view, nil
}

func (s *mcpServer) readWidget(_ context.Context, user *authenticatedUser, in mcpWidgetInput) (mcpWidget, error) {
	notFound := fmt.Errorf("there's no widget %q, list_pages has the ones you can read", in.Widget)
	id, err := strconv.ParseUint(in.Widget, 10, 64)
	if err != nil {
		return mcpWidget{}, notFound
	}
	w, ok := s.app.widgetByID[id]
	p := s.app.widgetToPage[id]
	if !ok || p == nil || !s.canRead(user, p, w) {
		return mcpWidget{}, notFound
	}
	if !p.lockWithin(mcpPageWait) {
		return mcpWidget{}, errMCPPageBusy
	}
	defer p.mu.Unlock()

	if now := time.Now(); w.requiresUpdate(&now) || w.IsLazyLoad() {
		w.update(withSharedFetchMaxAge(context.Background(), w.getCacheDuration()))
	}
	return newMCPWidgetWithContent(w, "", mcpWidgetLimits), nil
}

func (s *mcpServer) readTodos(_ context.Context, user *authenticatedUser, _ mcpNoInput) (mcpTodoLists, error) {
	out := mcpTodoLists{Lists: []mcpTodoList{}}
	seen := map[string]bool{}
	var failed error
	for _, p := range s.pagesFor(user) {
		s.visibleWidgets(user, p, func(w widget, _ string) {
			todo, ok := w.(*todoWidget)
			if !ok || todo.Storage != "server" || seen[todo.TodoID] || s.app.todoStorage == nil || !s.canReadTodoList(user, todo.TodoID) {
				return
			}
			seen[todo.TodoID] = true

			key, personal := todo.TodoID, s.app.todoPerPerson[todo.TodoID]
			if personal {
				key = personalTodoKey(todo.TodoID, user)
			}
			tasks, err := s.app.todoStorage.loadTasks(key)
			if err != nil {
				failed = fmt.Errorf("the to-do list %q couldn't be read", todo.TodoID)
				return
			}
			if tasks == nil {
				tasks = []todoTask{}
			}
			out.Lists = append(out.Lists, mcpTodoList{ID: todo.TodoID, Title: todo.GetTitle(), Page: p.Slug, Personal: personal, Tasks: tasks})
		})
	}
	return out, failed
}

// canReadTodoList is authorizeTodoRequest's rule: allowed on every page with
// the list, and signed in for a personal one.
func (s *mcpServer) canReadTodoList(user *authenticatedUser, listID string) bool {
	for _, p := range s.app.todoListIDToPages[listID] {
		if !s.app.canUserAccessPage(user, p) {
			return false
		}
	}
	return user != nil || !s.app.todoPerPerson[listID]
}

func (s *mcpServer) readCalendar(ctx context.Context, user *authenticatedUser, in mcpCalendarInput) (mcpCalendar, error) {
	now := time.Now()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	if in.Month != "" {
		var err error
		if month, err = time.Parse("2006-01", in.Month); err != nil {
			return mcpCalendar{}, errors.New("month must look like 2026-12")
		}
	}
	if !withinCalendarReleaseRange(month.Year(), month.Month(), now) {
		return mcpCalendar{}, errors.New("that month is too far away, the calendar widget doesn't show it either")
	}

	out := mcpCalendar{Month: month.Format("2006-01"), Releases: []mcpRelease{}}
	seen := map[mcpRelease]bool{}
	for _, p := range s.pagesFor(user) {
		s.visibleWidgets(user, p, func(w widget, _ string) {
			calendar, ok := w.(*calendarWidget)
			if !ok || !calendar.HasReleases() {
				return
			}
			for date, items := range calendar.getReleasesForMonth(ctx, month.Year(), month.Month()) {
				// The widget also fetches the days around the month.
				if !strings.HasPrefix(date, out.Month) {
					continue
				}
				for _, item := range items {
					release := mcpRelease{
						Date: date, Title: item.Title, Type: item.Type, State: item.State, Source: item.Source,
						Description: shortenText(item.Description, 300),
					}
					if !seen[release] {
						seen[release] = true
						out.Releases = append(out.Releases, release)
					}
				}
			}
		})
	}
	sort.Slice(out.Releases, func(i, j int) bool {
		a, b := out.Releases[i], out.Releases[j]
		return a.Date < b.Date || a.Date == b.Date && a.Title < b.Title
	})
	return out, nil
}

func newMCPWidget(w widget, in string) mcpWidget {
	view := mcpWidget{ID: strconv.FormatUint(w.GetID(), 10), Type: w.GetType(), Title: w.GetTitle(), In: in}
	if err := w.GetError(); err != nil {
		view.Error = shortenText(redactSecretQueryParams(err.Error()), 500)
	}
	return view
}

// newMCPWidgetWithContent reads a widget the way the read API does. Widgets
// whose content is markup, such as custom-api, html and markdown, are given as
// the text on screen instead.
func newMCPWidgetWithContent(w widget, in string, limits mcpLimits) mcpWidget {
	view := newMCPWidget(w, in)
	switch w := w.(type) {
	case *todoWidget:
		view.Text = "Use read_todos for the tasks on this list."
		if w.Storage != "server" {
			view.Text = "This list is kept in each browser, not on the server, so it can't be read here."
		}
		return view
	case *customAPIWidget, *dynawidgetsWidget, *extensionWidget, *htmlWidget, *markdownWidget:
		view.Text = shortenText(htmlToText(string(w.Render())), limits.text)
		return view
	case *calendarWidget:
		view.Text = "Use read_calendar for the releases in this calendar."
		return view
	}
	if data, ok := limits.shorten(newAPIWidgetView(w, true).Data).(map[string]any); ok && len(data) > 0 {
		view.Data = data
	}
	return view
}

// shorten cuts long texts and lists, and says how much it left out.
func (l mcpLimits) shorten(v any) any {
	switch v := v.(type) {
	case string:
		if strings.HasPrefix(v, "data:") {
			return "(embedded file left out)"
		}
		return shortenText(v, l.text)
	case []byte:
		return "(binary data left out)"
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			if strings.HasSuffix(key, "HTML") {
				if s, ok := value.(string); ok {
					value = htmlToText(s)
				}
			}
			out[key] = l.shorten(value)
		}
		return out
	case []any:
		kept := v[:min(len(v), l.list)]
		out := make([]any, 0, len(kept)+1)
		for _, item := range kept {
			out = append(out, l.shorten(item))
		}
		if left := len(v) - len(kept); left > 0 {
			out = append(out, fmt.Sprintf("(%d more left out)", left))
		}
		return out
	}
	return v
}

func shortenText(s string, limit int) string {
	short, cut := limitStringLength(s, limit)
	if cut {
		return short + "… (shortened)"
	}
	return short
}

// htmlToText keeps the words of a piece of HTML, one line per block.
func htmlToText(markup string) string {
	var out strings.Builder
	hidden := 0
	tokens := html.NewTokenizer(strings.NewReader(markup))
	for {
		kind := tokens.Next()
		switch kind {
		case html.ErrorToken:
			return tidyLines(out.String())
		case html.TextToken:
			if hidden == 0 {
				out.WriteString(strings.ReplaceAll(string(tokens.Text()), "\n", " "))
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := tokens.TagName()
			switch atom.Lookup(name) {
			case atom.Script, atom.Style, atom.Svg, atom.Template, atom.Noscript:
				if kind == html.StartTagToken {
					hidden++
				} else if kind == html.EndTagToken && hidden > 0 {
					hidden--
				}
			case atom.A, atom.B, atom.Strong, atom.I, atom.Em, atom.Code, atom.Small, atom.Img, atom.Sub, atom.Sup, atom.U, atom.S:
			case atom.Span, atom.Td, atom.Th:
				out.WriteByte(' ')
			default:
				out.WriteByte('\n')
			}
		}
	}
}

func tidyLines(s string) string {
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
