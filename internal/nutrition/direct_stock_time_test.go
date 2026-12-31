package nutrition

import (
	"reflect"
	"testing"
	"time"
)

func TestDirectStockMealExactTiming(t *testing.T) {
	for _, spec := range []struct {
		name          string
		consumedAfter time.Duration
		omitTime      bool
		countOffsets  []time.Duration
		wantExact     bool
		wantCount     int
		wantPosition  string
	}{
		{name: "without_count", consumedAfter: 2 * time.Hour, wantExact: true, wantCount: -1},
		{name: "count_before_purchase", consumedAfter: 2 * time.Hour, countOffsets: []time.Duration{-time.Hour}, wantExact: true, wantCount: -1},
		{name: "time_before_purchase", consumedAfter: -time.Minute, countOffsets: []time.Duration{time.Hour}, wantCount: -1},
		{name: "time_in_future", consumedAfter: 72 * time.Hour, countOffsets: []time.Duration{time.Hour}, wantCount: -1},
		{name: "without_time", omitTime: true, countOffsets: []time.Duration{time.Hour}, wantCount: -1},
		{name: "time_equals_count", consumedAfter: 2 * time.Hour, countOffsets: []time.Duration{2 * time.Hour}, wantExact: true, wantCount: 0, wantPosition: "before"},
		// Insert the older physical count last. The anchor must be chosen by
		// observation time, even when the earlier count would put the meal after it.
		{name: "latest_count", consumedAfter: 2 * time.Hour, countOffsets: []time.Duration{3 * time.Hour, time.Hour}, wantExact: true, wantCount: 0, wantPosition: "before"},
		{name: "time_after_latest_count", consumedAfter: 4 * time.Hour, countOffsets: []time.Duration{3 * time.Hour, time.Hour}, wantExact: true, wantCount: 0, wantPosition: "after"},
	} {
		t.Run(spec.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			ctx := t.Context()
			const name = "Тестовая крупа"
			purchase := time.Now().UTC().Truncate(time.Microsecond).Add(-48 * time.Hour)
			lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "g", 500000, purchase), time.Time{})
			var counts []StockCount
			for _, offset := range spec.countOffsets {
				count, created, err := f.store.CreateStockCount(ctx, inventoryOwner, CreateStockCount{
					Name: name, QuantityMilli: new(int64(400000)), QuantityUnit: "g", CountedAt: purchase.Add(offset),
				})
				if err != nil || !created {
					t.Fatalf("create count: %+v created=%t: %v", count, created, err)
				}
				counts = append(counts, count)
			}
			eaten := purchase.Add(spec.consumedAfter)
			input := CreateMeal{
				Name: name, Date: eaten.Format(time.DateOnly), Grams: 100, ConsumedAt: &eaten,
				StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: 100000, QuantityUnit: "g"},
			}
			if spec.omitTime {
				input.ConsumedAt = nil
			}
			meal, err := f.store.CreateStockMeal(ctx, inventoryOwner, "direct-stock-time", input)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(meal.ConsumedAt, input.ConsumedAt) {
				t.Fatalf("creation changed the confirmed meal time: got %v, want %v", meal.ConsumedAt, input.ConsumedAt)
			}
			var wantCountID, wantPosition *string
			if spec.wantCount >= 0 {
				wantCountID = &counts[spec.wantCount].ID
				wantPosition = &spec.wantPosition
			}
			checkDebit := func() {
				t.Helper()
				var first, last *time.Time
				var anchor, position *string
				var follows bool
				var quantity int64
				if err := f.pool.QueryRow(ctx, `SELECT spent_not_before, spent_not_after, time_count_id::text, count_position, follows_portion, quantity_milli
					FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, inventoryOwner, meal.ID).
					Scan(&first, &last, &anchor, &position, &follows, &quantity); err != nil {
					t.Fatal(err)
				}
				if spec.wantExact {
					if first == nil || last == nil || !first.Equal(eaten) || !last.Equal(eaten) {
						t.Errorf("exact stock time = [%v, %v], want %v", first, last, eaten)
					}
				} else if first != nil || last != nil {
					t.Errorf("unproven stock time must remain unknown: [%v, %v]", first, last)
				}
				if !reflect.DeepEqual(anchor, wantCountID) || !reflect.DeepEqual(position, wantPosition) || !follows || quantity != 100000 {
					t.Errorf("wrong debit anchor=%v position=%v follows_portion=%v quantity=%d", anchor, position, follows, quantity)
				}
			}
			checkDebit()
			replay, err := f.store.CreateStockMeal(ctx, inventoryOwner, "direct-stock-time", input)
			if err != nil || !reflect.DeepEqual(replay, meal) {
				t.Fatalf("exact replay: %+v %v", replay, err)
			}
			checkDebit()
			remaining, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
			if err != nil || remaining.RemainingQuantityMilli != 400000 {
				t.Fatalf("direct debit was not applied exactly once: %+v %v", remaining, err)
			}
		})
	}
}
