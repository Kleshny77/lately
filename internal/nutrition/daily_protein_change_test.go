package nutrition

import (
	"reflect"
	"testing"
	"time"
)

func TestMealProteinChangePreservesEndpointDirections(t *testing.T) {
	after := Meal{CompositionVersionID: new("confirmed"), ProteinMg: new(150)}
	for _, tc := range []struct {
		name   string
		before Meal
		delta  *DisplayedProteinDelta
	}{
		{
			name:   "narrowed range moves endpoints in opposite directions",
			before: Meal{EstimatedProteinMg: &AmountRange{Min: 100, Max: 200}},
			delta:  &DisplayedProteinDelta{LowerMg: 50, UpperMg: -50},
		},
		{
			name:   "equal estimate still becomes confirmed",
			before: Meal{EstimatedProteinMg: &AmountRange{Min: 150, Max: 150}},
			delta:  &DisplayedProteinDelta{},
		},
		{
			name:   "equal confirmed amounts do not affect the display",
			before: Meal{CompositionVersionID: new("previous"), ProteinMg: new(150)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := explainMealProteinChange("owned-meal-id", tc.before, after, time.Now())
			if tc.delta == nil {
				if got != nil {
					t.Fatalf("no-op change returned %+v", got)
				}
				return
			}
			if got == nil || got.MealID != "owned-meal-id" || !reflect.DeepEqual(got.DisplayedDelta, tc.delta) {
				t.Fatalf("change = %+v, want displayed deltas %+v", got, tc.delta)
			}
		})
	}
}
