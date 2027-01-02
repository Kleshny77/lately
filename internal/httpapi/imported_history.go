package httpapi

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const ImportedHistoryPath = "/v1/history/imported"

type importedHistoryMeal struct {
	ID       string   `json:"id"`
	Date     *string  `json:"date"`
	Name     string   `json:"name"`
	Portion  *string  `json:"portion"`
	Time     *string  `json:"time"`
	Calories *float64 `json:"calories"`
	ProteinG *float64 `json:"protein_g"`
	FatG     *float64 `json:"fat_g"`
	CarbsG   *float64 `json:"carbs_g"`
}

type importedHistoryResponse struct {
	Meals []importedHistoryMeal `json:"meals"`
}

func NewImportedHistoryHandler(pool *pgxpool.Pool, sessions sessions) http.Handler {
	return newImportedHistoryHandler(pool, sessions, pgx.Identifier{"public", "imported_history"})
}

func newImportedHistoryHandler(pool *pgxpool.Pool, sessions sessions, table pgx.Identifier) http.Handler {
	// Select only the fields needed by the interface. In particular, never expose
	// the original payload, notes or unrelated archived records.
	relation := table.Sanitize()
	query := `SELECT r.payload->>'id', r.payload->>'observed_date',
		COALESCE(m.payload->>'food', ''), m.payload->>'portion', m.payload->>'meal_time',
		CASE WHEN jsonb_typeof(m.payload->'calories') = 'number' THEN (m.payload->>'calories')::double precision END,
		CASE WHEN jsonb_typeof(m.payload->'protein_g') = 'number' THEN (m.payload->>'protein_g')::double precision END,
		CASE WHEN jsonb_typeof(m.payload->'fat_g') = 'number' THEN (m.payload->>'fat_g')::double precision END,
		CASE WHEN jsonb_typeof(m.payload->'carbs_g') = 'number' THEN (m.payload->>'carbs_g')::double precision END
		FROM ` + relation + ` r
		JOIN ` + relation + ` m ON m.account_id = r.account_id
			AND m.source_table = 'meal_records' AND m.payload->>'record_id' = r.payload->>'id'
		WHERE r.account_id = $1 AND r.source_table = 'records'
			AND r.payload->>'active' = '1' AND r.payload->>'kind' = 'meal'
		ORDER BY r.payload->>'observed_date' DESC NULLS LAST, m.payload->>'meal_time' DESC NULLS LAST, r.payload->>'id'`
	auth := api{sessions: sessions}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ImportedHistoryPath, auth.withSession(func(w http.ResponseWriter, r *http.Request, account string) {
		if !readEmptyBody(w, r) {
			return
		}
		if r.URL.RawQuery != "" {
			invalid(w, "query")
			return
		}
		result := importedHistoryResponse{Meals: []importedHistoryMeal{}}
		rows, err := pool.Query(r.Context(), query, account)
		if err != nil {
			var dbError *pgconn.PgError
			if errors.As(err, &dbError) && dbError.Code == "42P01" {
				// The optional archive is provisioned by the importer.
				writeJSON(w, http.StatusOK, result)
				return
			}
			writeError(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var meal importedHistoryMeal
			if err := rows.Scan(&meal.ID, &meal.Date, &meal.Name, &meal.Portion, &meal.Time, &meal.Calories, &meal.ProteinG, &meal.FatG, &meal.CarbsG); err != nil {
				writeError(w, err)
				return
			}
			result.Meals = append(result.Meals, meal)
		}
		if err := rows.Err(); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
