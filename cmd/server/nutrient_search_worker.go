package main

import (
	"context"
	"log"
	"time"
)

const nutrientSearchPollInterval = time.Second

func runNutrientSearchWorker(ctx context.Context, processNext func(context.Context) (bool, error), pollInterval time.Duration) {
	failed := false
	for ctx.Err() == nil {
		processed, err := processNext(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !failed {
			log.Print("Nutrient search worker failed to process the queue. Retrying.")
		}
		failed = err != nil
		if processed && err == nil {
			continue
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
