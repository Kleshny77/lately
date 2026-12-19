package nutrition

import (
	"testing"
	"time"
)

func TestOpenWakeFoodDayRequiresChronologicalLatestWake(t *testing.T) {
	latest := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	windows := []confirmedWakeWindow{
		{following: FoodDayWake{Date: "2026-12-04", At: latest.Add(time.Hour)}},
		{following: FoodDayWake{Date: "2026-12-05", At: latest}},
	}
	if wake, until := openWakeFoodDay(windows); wake.Date != "" || !until.IsZero() {
		t.Fatalf("reversed wake order produced an open food day: %+v until %s", wake, until)
	}
	windows[0].following.At = latest.Add(-time.Hour)
	if wake, until := openWakeFoodDay(windows); wake != windows[1].following || !until.Equal(latest.Add(48*time.Hour)) {
		t.Fatalf("open food day = %+v until %s", wake, until)
	}
}
