package diary

import (
	"slices"
	"strings"
	"testing"
)

func TestAutomaticDayTitleSelectsConfirmedWording(t *testing.T) {
	const long = "В библиотеке нашёл книгу по истории города и записал несколько важных деталей на полях блокнота."
	const excerpt = "В библиотеке нашёл книгу по истории города и записал несколько важных…"
	fullLength := "А " + strings.Repeat("я", automaticTitleMaxRunes-2)
	for _, test := range []struct {
		name   string
		events []string
		want   string
	}{
		{"none", []string{" ", "…?!", "☀️", "42 00", strings.Repeat("я", 80)}, ""},
		{"one", []string{" \r\nЗабрал\u00a0книги\tв  библиотеке.\n "}, "Забрал книги в библиотеке"},
		{"two chosen over singleton", []string{"Дома", "Тренировка в парке", "Встреча с командой."}, "Встреча с командой · Тренировка в парке"},
		{"duplicates", []string{"поездка в музей!", "ПОЕЗДКА В МУЗЕЙ", "Поездка  в музей.", "Прогулка у реки"}, "Поездка в музей · Прогулка у реки"},
		{"long only", []string{long}, excerpt},
		{"excerpt over singleton", []string{"Дома", long}, excerpt},
		{"whole phrase over excerpt", []string{long, "Тренировка в парке"}, "Тренировка в парке"},
		{"code point cap", []string{fullLength, "Быстрая прогулка"}, fullLength},
	} {
		t.Run(test.name, func(t *testing.T) {
			reversed := slices.Clone(test.events)
			slices.Reverse(reversed)
			for _, events := range [][]string{test.events, reversed} {
				if got := automaticDayTitle(events); got != test.want {
					t.Fatalf("automatic title = %q, want %q", got, test.want)
				}
			}
		})
	}
}
