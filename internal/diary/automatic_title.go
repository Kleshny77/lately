package diary

import (
	"context"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/text/cases"
)

const automaticTitleMaxRunes = 72
const automaticTitleSeparator = " · "

func refreshDayTitleAfterEvents(ctx context.Context, tx pgx.Tx, account string, day pgtype.Date) error {
	var revision int64
	var source *string
	if err := tx.QueryRow(ctx, `
		INSERT INTO diary_day_titles (account_id, entry_date, revision)
		VALUES ($1, $2, 1)
		ON CONFLICT (account_id, entry_date)
		DO UPDATE SET revision = diary_day_titles.revision + 1
		RETURNING revision, source`, account, day).Scan(&revision, &source); err != nil {
		return err
	}
	if source != nil && *source == string(DayTitleSourceManual) {
		return nil
	}

	// A separate statement sees events committed by earlier writers of this day
	// even when the upsert had to wait for the title row.
	rows, err := tx.Query(ctx, `
		SELECT unnest(entry.events) FROM diary_entries AS entry
		WHERE entry.account_id = $1 AND entry.entry_date = $2
		UNION ALL
		SELECT clarification.event FROM diary_entries AS entry
		JOIN diary_entry_clarifications AS clarification
			ON clarification.account_id = entry.account_id AND clarification.entry_id = entry.id
		WHERE entry.account_id = $1 AND entry.entry_date = $2`, account, day)
	if err != nil {
		return err
	}
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	title := automaticDayTitle(events)
	if title == "" {
		return nil
	}
	_, err = tx.Exec(ctx, `
		UPDATE diary_day_titles SET title = $4, source = 'automatic'
		WHERE account_id = $1 AND entry_date = $2 AND revision = $3
			AND source IS DISTINCT FROM 'manual'`, account, day, revision, title)
	return err
}

type titleCandidate struct {
	text      string
	runes     int
	multiword bool
}

func automaticDayTitle(events []string) string {
	fold := cases.Fold()
	candidates := make(map[string]titleCandidate)
	preferMultiword := false
	var fallback, fallbackKey string
	fallbackMultiword := false
	for _, event := range events {
		fields := strings.Fields(event)
		text := strings.TrimRight(strings.Join(fields, " "), " .,!?:;…。，！？：；")
		length := utf8.RuneCountInString(text)
		if length > automaticTitleMaxRunes {
			prefix, multiword := automaticTitlePrefix(fields)
			if prefix == "" {
				continue
			}
			key := fold.String(prefix)
			preferPrefix := key < fallbackKey || (key == fallbackKey && preferredTitleSpelling(prefix, fallback))
			if fallback == "" || (multiword && !fallbackMultiword) || (multiword == fallbackMultiword && preferPrefix) {
				fallback, fallbackKey = prefix, key
				fallbackMultiword = multiword
			}
			continue
		}
		words := 0
		for _, field := range fields {
			if strings.ContainsFunc(field, unicode.IsLetter) {
				words++
			}
		}
		if words == 0 {
			continue
		}
		multiword := words > 1
		preferMultiword = preferMultiword || multiword
		key := fold.String(text)
		if current, ok := candidates[key]; !ok || preferredTitleSpelling(text, current.text) {
			candidates[key] = titleCandidate{text, length, multiword}
		}
	}

	keys := make([]string, 0, len(candidates))
	for key, candidate := range candidates {
		if candidate.multiword == preferMultiword {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 || (!preferMultiword && fallbackMultiword) {
		return fallback
	}
	slices.Sort(keys)
	first := candidates[keys[0]]
	if preferMultiword {
		room := automaticTitleMaxRunes - first.runes - utf8.RuneCountInString(automaticTitleSeparator)
		for _, key := range keys[1:] {
			if next := candidates[key]; next.runes <= room {
				return first.text + automaticTitleSeparator + next.text
			}
		}
	}
	return first.text
}

func automaticTitlePrefix(fields []string) (prefix string, multiword bool) {
	// Leave space for an ellipsis and never cut a word.
	var used, count, words int
	for _, word := range fields {
		length := utf8.RuneCountInString(word)
		if count > 0 {
			length++
		}
		if used+length >= automaticTitleMaxRunes {
			break
		}
		used += length
		count++
		if strings.ContainsFunc(word, unicode.IsLetter) {
			words++
		}
	}
	if words == 0 {
		return "", false
	}
	return strings.Join(fields[:count], " ") + "…", words > 1
}

func preferredTitleSpelling(candidate, current string) bool {
	candidateHasLower := strings.ContainsFunc(candidate, unicode.IsLower)
	currentHasLower := strings.ContainsFunc(current, unicode.IsLower)
	if candidateHasLower != currentHasLower {
		return candidateHasLower
	}
	return candidate < current
}
