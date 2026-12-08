package dynacat

import "time"

// A widget that keeps showing old data because its service stopped answering
// looks exactly like a healthy one, which on a wall tablet nobody questions.
// When the data is older than it should be, the header now says so with a
// small "updated 2h ago", ticking along with the other relative times.

// staleAfterMin keeps quick-refreshing widgets from flagging after one slow update.
const staleAfterMin = 10 * time.Minute

func (w *widgetBase) markFresh() {
	w.lastFresh = time.Now()
}

// UpdatedAt is when the widget last got good data; zero if it never has.
func (w *widgetBase) UpdatedAt() time.Time {
	return w.lastFresh
}

// IsStale reports whether the widget is showing data older than it should be.
func (w *widgetBase) IsStale() bool {
	if w.lastFresh.IsZero() || !w.ContentAvailable || w.cacheType == cacheTypeInfinite {
		return false
	}
	if w.Error != nil {
		return true
	}

	expected := time.Hour
	if w.cacheType == cacheTypeDuration {
		expected = w.cacheDuration
		if w.CustomCacheDuration == 0 && w.UpdateInterval != nil && *w.UpdateInterval > 0 {
			expected = time.Duration(*w.UpdateInterval)
		}
	}

	limit := 2 * expected
	if limit < staleAfterMin {
		limit = staleAfterMin
	}
	return time.Since(w.lastFresh) > limit
}
