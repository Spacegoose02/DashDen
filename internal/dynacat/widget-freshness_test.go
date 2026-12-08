package dynacat

import (
	"errors"
	"testing"
	"time"
)

func TestWidgetIsStale(t *testing.T) {
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	interval := updateIntervalField(2 * time.Minute)

	cases := map[string]struct {
		w    widgetBase
		want bool
	}{
		"never loaded": {widgetBase{ContentAvailable: true, cacheType: cacheTypeDuration, cacheDuration: time.Hour}, false},
		"fresh": {widgetBase{ContentAvailable: true, cacheType: cacheTypeDuration, cacheDuration: time.Hour, lastFresh: ago(30 * time.Minute)}, false},
		"past twice the cache": {widgetBase{ContentAvailable: true, cacheType: cacheTypeDuration, cacheDuration: time.Hour, lastFresh: ago(3 * time.Hour)}, true},
		"short cache gets ten minutes": {widgetBase{ContentAvailable: true, cacheType: cacheTypeDuration, cacheDuration: time.Minute, lastFresh: ago(5 * time.Minute)}, false},
		"update interval counts": {widgetBase{ContentAvailable: true, cacheType: cacheTypeDuration, cacheDuration: 24 * time.Hour, UpdateInterval: &interval, lastFresh: ago(15 * time.Minute)}, true},
		"old data after an error": {widgetBase{ContentAvailable: true, Error: errors.New("down"), cacheType: cacheTypeDuration, cacheDuration: time.Hour, lastFresh: ago(time.Minute)}, true},
		"error with nothing to show": {widgetBase{ContentAvailable: false, Error: errors.New("down"), cacheType: cacheTypeDuration, lastFresh: ago(time.Hour)}, false},
		"never refreshes": {widgetBase{ContentAvailable: true, cacheType: cacheTypeInfinite, lastFresh: ago(48 * time.Hour)}, false},
	}
	for name, c := range cases {
		if got := c.w.IsStale(); got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}

func TestWidgetMarkedFreshAfterUpdate(t *testing.T) {
	w := widgetBase{cacheType: cacheTypeDuration, cacheDuration: time.Hour}
	w.canContinueUpdateAfterHandlingErr(errors.New("down"))
	if !w.UpdatedAt().IsZero() {
		t.Fatal("a failed update marked the widget fresh")
	}
	w.canContinueUpdateAfterHandlingErr(nil)
	if time.Since(w.UpdatedAt()) > time.Second {
		t.Fatal("a good update didn't mark the widget fresh")
	}
}
